package cliproxy

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const codexCatalogWorkers = 4

var errCodexCatalogSuperseded = errors.New("codex: catalog refresh superseded")

type codexCatalogFetchFunc func(ctx context.Context, client *http.Client, baseURL, accessToken, accountID string) (*codex.Catalog, error)

// codexCatalogRefresher discovers live per-account model directories for Codex OAuth
// credentials via /backend-api/codex/models on a dedicated worker pool and triggers
// immediate re-discovery when a credential reports model_not_in_access / model_not_found.
type codexCatalogRefresher struct {
	coreauth.NoopHook
	service     *Service
	cancel      context.CancelFunc
	done        chan struct{}
	wake        chan struct{}
	jobs        chan *codexCatalogJob
	results     chan *codexCatalogJob
	removeHook  func()
	fetchFn     codexCatalogFetchFunc
	nowFn       func() time.Time
	onPublished func(authID string)
	pending     sync.Map // Auth IDs dirtied by lifecycle hooks.
	selfHeal    sync.Map // Auth IDs whose model_not_found/model_not_in_access error requires re-discovery.
	// Only the scheduler goroutine accesses the following state.
	waiting  []*codexCatalogJob
	states   map[string]*codexCatalogState
	inFlight map[string]*codexCatalogJob
}

type codexCatalogIdentity struct {
	epoch, credentialVersion    uint64
	account, base, token, proxy string
}

func codexCatalogIdentityFor(auth *coreauth.Auth) codexCatalogIdentity {
	if auth == nil {
		return codexCatalogIdentity{}
	}
	account, _ := auth.Metadata["account_id"].(string)
	token, _ := auth.Metadata["access_token"].(string)
	base := ""
	if auth.Attributes != nil {
		base = strings.TrimSpace(auth.Attributes["base_url"])
	}
	if base == "" {
		base, _ = auth.Metadata["base_url"].(string)
	}
	return codexCatalogIdentity{
		epoch:             auth.RegistrationEpoch,
		credentialVersion: auth.CredentialVersion,
		account:           strings.TrimSpace(account),
		base:              strings.TrimSpace(base),
		token:             strings.TrimSpace(token),
		proxy:             strings.TrimSpace(auth.ProxyURL),
	}
}

func isCodexOAuthCatalogAuth(auth *coreauth.Auth) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), codex.Provider) {
		return false
	}
	return auth.AuthKind() != "apikey"
}

type codexCatalogState struct {
	identity       codexCatalogIdentity
	catalog        *codex.Catalog
	disabled       bool
	refresh        bool
	retryAt        time.Time
	lastSelfHealAt time.Time
}

type codexCatalogJob struct {
	ctx       context.Context
	cancel    context.CancelFunc
	auth      *coreauth.Auth
	identity  codexCatalogIdentity
	succeeded bool
}

func (s *Service) startCodexCatalogRefresh(ctx context.Context) *codexCatalogRefresher {
	if s == nil || s.coreManager == nil {
		return nil
	}
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if s.codexCatalogs != nil {
		return s.codexCatalogs
	}
	ctx, cancel := context.WithCancel(ctx)
	r := &codexCatalogRefresher{
		service:  s,
		cancel:   cancel,
		done:     make(chan struct{}),
		wake:     make(chan struct{}, 1),
		jobs:     make(chan *codexCatalogJob, 1),
		results:  make(chan *codexCatalogJob, 1),
		fetchFn:  codex.FetchCatalog,
		nowFn:    time.Now,
		states:   make(map[string]*codexCatalogState),
		inFlight: make(map[string]*codexCatalogJob),
	}
	r.removeHook = s.coreManager.AddHook(r)
	s.codexCatalogs = r
	go r.run(ctx)
	return r
}

func (r *codexCatalogRefresher) now() time.Time {
	if r != nil && r.nowFn != nil {
		return r.nowFn()
	}
	return time.Now()
}

func (r *codexCatalogRefresher) triggerWake() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *codexCatalogRefresher) OnAuthRegistered(ctx context.Context, auth *coreauth.Auth) {
	r.OnAuthUpdated(ctx, auth)
}

func (r *codexCatalogRefresher) OnAuthUpdated(_ context.Context, auth *coreauth.Auth) {
	if !isCodexOAuthCatalogAuth(auth) {
		return
	}
	r.pending.Store(auth.ID, struct{}{})
	r.triggerWake()
}

// OnResult reacts to permanent model-access rejections (e.g. model_not_in_access)
// by scheduling an immediate catalog re-fetch so revoked models drop out of /v1/models.
func (r *codexCatalogRefresher) OnResult(_ context.Context, result coreauth.Result) {
	if result.Success || result.Error == nil || result.AuthID == "" {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(result.Provider), codex.Provider) {
		return
	}
	if !coreauth.IsModelSupportResultError(result.Error) {
		return
	}
	r.selfHeal.Store(result.AuthID, struct{}{})
	r.pending.Store(result.AuthID, struct{}{})
	r.triggerWake()
}

func (r *codexCatalogRefresher) run(ctx context.Context) {
	var workers sync.WaitGroup
	for range codexCatalogWorkers {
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
		var jobs chan *codexCatalogJob
		var next *codexCatalogJob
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

func (r *codexCatalogRefresher) finish(job *codexCatalogJob, now time.Time) {
	if r.inFlight[job.auth.ID] != job {
		return
	}
	delete(r.inFlight, job.auth.ID)
	if state := r.states[job.auth.ID]; state != nil && state.identity == job.identity {
		if !job.succeeded {
			state.retryAt = now.Add(codex.CatalogRetryDelay)
		} else {
			state.retryAt = time.Time{}
		}
	}
}

func (r *codexCatalogRefresher) cancelJob(id string) {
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

func (r *codexCatalogRefresher) reconcile(ctx context.Context, now time.Time) {
	seen := make(map[string]bool)
	for _, id := range r.service.coreManager.IDsByProvider(codex.Provider) {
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

func (r *codexCatalogRefresher) reconcileID(ctx context.Context, id string, now time.Time) {
	_, wantSelfHeal := r.selfHeal.LoadAndDelete(id)
	auth, found := r.service.coreManager.GetByID(id)
	if !found || !isCodexOAuthCatalogAuth(auth) {
		delete(r.states, id)
		r.cancelJob(id)
		return
	}
	identity := codexCatalogIdentityFor(auth)
	disabled := auth.Disabled || auth.Status == coreauth.StatusDisabled
	catalog := auth.ActiveCodexCatalog()
	state := r.states[auth.ID]
	publish := state != nil && (state.identity.epoch != identity.epoch || state.disabled != disabled || !state.catalog.SameModels(catalog))
	if state == nil {
		state = &codexCatalogState{identity: identity}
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
		if state.lastSelfHealAt.IsZero() || now.Sub(state.lastSelfHealAt) >= codex.CatalogSelfHealMinInterval {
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
	if disabled || identity.token == "" || now.Before(state.retryAt) {
		return
	}
	if !state.refresh && !catalog.NeedsRefresh(now) {
		return
	}
	jobCtx, cancel := context.WithCancel(ctx)
	job := &codexCatalogJob{ctx: jobCtx, cancel: cancel, auth: auth, identity: identity}
	select {
	case r.jobs <- job:
	default:
		r.waiting = append(r.waiting, job)
	}
	r.inFlight[auth.ID] = job
	state.refresh = false
}

func (r *codexCatalogRefresher) fetch(job *codexCatalogJob) error {
	if err := job.ctx.Err(); err != nil {
		return err
	}
	ctx := r.service.coreManager.WithAuthTransport(job.ctx, job.auth)
	client := helps.NewProxyAwareHTTPClient(ctx, r.service.currentConfig(), job.auth, 0)
	fetchFn := r.fetchFn
	if fetchFn == nil {
		fetchFn = codex.FetchCatalog
	}
	catalog, errFetch := fetchFn(ctx, client, job.identity.base, job.identity.token, job.identity.account)
	if errFetch != nil {
		log.Debugf("codex catalog discovery failed for auth %s: %v", job.auth.ID, errFetch)
		return errFetch
	}
	_, _, errCommit := r.service.coreManager.Modify(coreauth.WithSkipPersist(job.ctx), job.auth.ID, job.identity.epoch, func(current *coreauth.Auth) error {
		if !isCodexOAuthCatalogAuth(current) || current.Disabled || current.Status == coreauth.StatusDisabled || codexCatalogIdentityFor(current) != job.identity || current.CodexCatalog != job.auth.CodexCatalog {
			return errCodexCatalogSuperseded
		}
		current.CodexCatalog = catalog
		return nil
	})
	if errCommit != nil && !errors.Is(errCommit, errCodexCatalogSuperseded) {
		return errCommit
	}
	return nil
}
