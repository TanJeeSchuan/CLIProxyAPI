package cliproxy

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	claudecatalog "github.com/router-for-me/CLIProxyAPI/v8/internal/client/claude/catalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const claudeCatalogWorkers = 4

var errClaudeCatalogSuperseded = errors.New("claude: catalog refresh superseded")

type claudeCatalogFetchFunc func(ctx context.Context, client *http.Client, opts claudecatalog.FetchOptions) (*claudecatalog.Catalog, error)

// claudeCatalogRefresher discovers live per-account model directories for Claude
// credentials via Anthropic's read-only GET /v1/models endpoint on a dedicated
// worker pool and triggers immediate re-discovery when a credential reports a
// model not_found error.
type claudeCatalogRefresher struct {
	coreauth.NoopHook
	service     *Service
	cancel      context.CancelFunc
	done        chan struct{}
	wake        chan struct{}
	jobs        chan *claudeCatalogJob
	results     chan *claudeCatalogJob
	removeHook  func()
	fetchFn     claudeCatalogFetchFunc
	nowFn       func() time.Time
	onPublished func(authID string)
	pending     sync.Map
	selfHeal    sync.Map
	// Only the scheduler goroutine accesses the following state.
	waiting  []*claudeCatalogJob
	states   map[string]*claudeCatalogState
	inFlight map[string]*claudeCatalogJob
}

type claudeCatalogIdentity struct {
	epoch, credentialVersion        uint64
	base, token, apiKey, proxy, tag string
}

func claudeCatalogIdentityFor(auth *coreauth.Auth) claudeCatalogIdentity {
	if auth == nil {
		return claudeCatalogIdentity{}
	}
	token, _ := auth.Metadata["access_token"].(string)
	apiKey := ""
	base := ""
	if auth.Attributes != nil {
		apiKey = strings.TrimSpace(auth.Attributes["api_key"])
		base = strings.TrimSpace(auth.Attributes["base_url"])
	}
	if base == "" {
		base, _ = auth.Metadata["base_url"].(string)
	}
	return claudeCatalogIdentity{
		epoch:             auth.RegistrationEpoch,
		credentialVersion: auth.CredentialVersion,
		base:              strings.TrimSpace(base),
		token:             strings.TrimSpace(token),
		apiKey:            apiKey,
		proxy:             strings.TrimSpace(auth.ProxyURL),
		tag:               auth.AuthKind(),
	}
}

func (s *Service) isClaudeCatalogAuth(auth *coreauth.Auth) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), claudecatalog.Provider) {
		return false
	}
	if auth.AuthKind() == "apikey" {
		if entry := resolveConfigClaudeKeyForConfig(s.currentConfig(), auth); entry != nil && len(entry.Models) > 0 {
			return false
		}
	}
	return true
}

type claudeCatalogState struct {
	identity       claudeCatalogIdentity
	catalog        *claudecatalog.Catalog
	disabled       bool
	refresh        bool
	retryAt        time.Time
	lastSelfHealAt time.Time
}

type claudeCatalogJob struct {
	ctx       context.Context
	cancel    context.CancelFunc
	auth      *coreauth.Auth
	identity  claudeCatalogIdentity
	succeeded bool
}

func (s *Service) startClaudeCatalogRefresh(ctx context.Context) *claudeCatalogRefresher {
	if s == nil || s.coreManager == nil {
		return nil
	}
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if s.claudeCatalogs != nil {
		return s.claudeCatalogs
	}
	ctx, cancel := context.WithCancel(ctx)
	r := &claudeCatalogRefresher{
		service:  s,
		cancel:   cancel,
		done:     make(chan struct{}),
		wake:     make(chan struct{}, 1),
		jobs:     make(chan *claudeCatalogJob, 1),
		results:  make(chan *claudeCatalogJob, 1),
		fetchFn:  claudecatalog.FetchCatalog,
		nowFn:    time.Now,
		states:   make(map[string]*claudeCatalogState),
		inFlight: make(map[string]*claudeCatalogJob),
	}
	r.removeHook = s.coreManager.AddHook(r)
	s.claudeCatalogs = r
	go r.run(ctx)
	return r
}

func (r *claudeCatalogRefresher) now() time.Time {
	if r != nil && r.nowFn != nil {
		return r.nowFn()
	}
	return time.Now()
}

func (r *claudeCatalogRefresher) triggerWake() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *claudeCatalogRefresher) OnAuthRegistered(ctx context.Context, auth *coreauth.Auth) {
	r.OnAuthUpdated(ctx, auth)
}

func (r *claudeCatalogRefresher) OnAuthUpdated(_ context.Context, auth *coreauth.Auth) {
	if r == nil || r.service == nil || !r.service.isClaudeCatalogAuth(auth) {
		return
	}
	r.pending.Store(auth.ID, struct{}{})
	r.triggerWake()
}

func isClaudeModelNotFoundError(err *coreauth.Error) bool {
	if err == nil {
		return false
	}
	if coreauth.IsModelSupportResultError(err) {
		return true
	}
	if err.HTTPStatus == http.StatusNotFound {
		lower := strings.ToLower(strings.TrimSpace(err.Message))
		if strings.Contains(lower, "model:") || strings.Contains(lower, "not_found_error") || strings.EqualFold(strings.TrimSpace(err.Code), "not_found_error") {
			return true
		}
	}
	return false
}

// OnResult reacts to permanent model-not-found rejections by scheduling an
// immediate catalog re-fetch so retired models drop out of /v1/models.
func (r *claudeCatalogRefresher) OnResult(_ context.Context, result coreauth.Result) {
	if result.Success || result.Error == nil || result.AuthID == "" {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(result.Provider), claudecatalog.Provider) {
		return
	}
	if !isClaudeModelNotFoundError(result.Error) {
		return
	}
	r.selfHeal.Store(result.AuthID, struct{}{})
	r.pending.Store(result.AuthID, struct{}{})
	r.triggerWake()
}

func (r *claudeCatalogRefresher) run(ctx context.Context) {
	var workers sync.WaitGroup
	for range claudeCatalogWorkers {
		workers.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case job := <-r.jobs:
					job.succeeded = r.fetch(job) == nil
					job.cancel()
					select {
					case r.results <- job:
					case <-ctx.Done():
						return
					}
				}
			}
		})
	}
	defer func() {
		if r.removeHook != nil {
			r.removeHook()
		}
		r.cancel()
		workers.Wait()
		close(r.done)
	}()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	r.reconcile(ctx, r.now())
	for {
		var jobs chan *claudeCatalogJob
		var next *claudeCatalogJob
		if len(r.waiting) != 0 {
			jobs, next = r.jobs, r.waiting[0]
		}
		select {
		case <-ctx.Done():
			return
		case jobs <- next:
			r.waiting[0] = nil
			r.waiting = r.waiting[1:]
		case <-r.wake:
			now := r.now()
			r.pending.Range(func(key, _ any) bool {
				r.pending.Delete(key)
				r.reconcileID(ctx, key.(string), now)
				return ctx.Err() == nil
			})
		case <-ticker.C:
			r.reconcile(ctx, r.now())
		case job := <-r.results:
			now := r.now()
			r.finish(job, now)
			r.reconcileID(ctx, job.auth.ID, now)
		}
	}
}

func (r *claudeCatalogRefresher) finish(job *claudeCatalogJob, now time.Time) {
	if r.inFlight[job.auth.ID] != job {
		return
	}
	delete(r.inFlight, job.auth.ID)
	if state := r.states[job.auth.ID]; state != nil && state.identity == job.identity {
		if !job.succeeded {
			state.retryAt = now.Add(claudecatalog.CatalogRetryDelay)
		} else {
			state.retryAt = time.Time{}
		}
	}
}

func (r *claudeCatalogRefresher) cancelJob(id string) {
	job := r.inFlight[id]
	if job == nil {
		return
	}
	job.cancel()
	if i := slices.Index(r.waiting, job); i >= 0 {
		r.waiting = slices.Delete(r.waiting, i, i+1)
		delete(r.inFlight, id)
	}
}

func (r *claudeCatalogRefresher) reconcile(ctx context.Context, now time.Time) {
	seen := make(map[string]bool)
	for _, id := range r.service.coreManager.IDsByProvider(claudecatalog.Provider) {
		if ctx.Err() != nil {
			return
		}
		seen[id] = true
		r.reconcileID(ctx, id, now)
	}
	for id := range r.states {
		if !seen[id] {
			delete(r.states, id)
			r.cancelJob(id)
		}
	}
}

func (r *claudeCatalogRefresher) reconcileID(ctx context.Context, id string, now time.Time) {
	_, wantSelfHeal := r.selfHeal.LoadAndDelete(id)
	auth, found := r.service.coreManager.GetByID(id)
	if !found || !r.service.isClaudeCatalogAuth(auth) {
		delete(r.states, id)
		r.cancelJob(id)
		return
	}
	identity := claudeCatalogIdentityFor(auth)
	disabled := auth.Disabled || auth.Status == coreauth.StatusDisabled
	catalog := auth.ActiveClaudeCatalog()
	state := r.states[auth.ID]
	publish := state != nil && (state.identity.epoch != identity.epoch || state.disabled != disabled || !state.catalog.SameModels(catalog))
	if state == nil {
		state = &claudeCatalogState{identity: identity}
		r.states[auth.ID] = state
		if catalog != nil {
			publish = true
		}
	} else if state.identity != identity {
		state.identity, state.refresh, state.retryAt = identity, true, time.Time{}
	}
	state.catalog, state.disabled = catalog, disabled
	if publish {
		r.service.refreshModelRegistrationForAuthWithContext(ctx, auth, nil)
		if r.onPublished != nil {
			r.onPublished(auth.ID)
		}
	}
	if wantSelfHeal && !disabled {
		if state.lastSelfHealAt.IsZero() || now.Sub(state.lastSelfHealAt) >= claudecatalog.CatalogSelfHealMinInterval {
			state.refresh = true
			state.retryAt = time.Time{}
			state.lastSelfHealAt = now
		}
	}
	if job := r.inFlight[auth.ID]; job != nil {
		if disabled || identity != job.identity {
			job.cancel()
		}
		return
	}
	if disabled || (identity.token == "" && identity.apiKey == "") || now.Before(state.retryAt) {
		return
	}
	if !state.refresh && !catalog.NeedsRefresh(now) {
		return
	}
	jobCtx, cancel := context.WithCancel(ctx)
	job := &claudeCatalogJob{ctx: jobCtx, cancel: cancel, auth: auth, identity: identity}
	select {
	case r.jobs <- job:
	default:
		r.waiting = append(r.waiting, job)
	}
	r.inFlight[auth.ID] = job
	state.refresh = false
}

func (r *claudeCatalogRefresher) fetch(job *claudeCatalogJob) error {
	if err := job.ctx.Err(); err != nil {
		return err
	}
	cfg := r.service.currentConfig()
	ctx := r.service.coreManager.WithAuthTransport(job.ctx, job.auth)
	client := helps.NewProxyAwareHTTPClient(ctx, cfg, job.auth, 0)
	fetchFn := r.fetchFn
	if fetchFn == nil {
		fetchFn = claudecatalog.FetchCatalog
	}
	cred := job.identity.token
	if cred == "" {
		cred = job.identity.apiKey
	}
	var prepareReq func(*http.Request)
	if job.identity.token != "" {
		profile := helps.ResolveClaudeDeviceProfile(job.auth, cred, nil, cfg)
		prepareReq = func(req *http.Request) {
			helps.ApplyClaudeDeviceProfileHeaders(req, profile)
		}
	}
	catalog, errFetch := fetchFn(ctx, client, claudecatalog.FetchOptions{
		BaseURL:        job.identity.base,
		AccessToken:    job.identity.token,
		APIKey:         job.identity.apiKey,
		PrepareRequest: prepareReq,
	})
	if errFetch != nil {
		log.Debugf("claude catalog discovery failed for auth %s: %v", job.auth.ID, errFetch)
		return errFetch
	}
	_, _, errCommit := r.service.coreManager.Modify(coreauth.WithSkipPersist(job.ctx), job.auth.ID, job.identity.epoch, func(current *coreauth.Auth) error {
		if !r.service.isClaudeCatalogAuth(current) || current.Disabled || current.Status == coreauth.StatusDisabled || claudeCatalogIdentityFor(current) != job.identity || current.ClaudeCatalog != job.auth.ClaudeCatalog {
			return errClaudeCatalogSuperseded
		}
		current.ClaudeCatalog = catalog
		return nil
	})
	if errCommit != nil && !errors.Is(errCommit, errClaudeCatalogSuperseded) {
		return errCommit
	}
	return nil
}
