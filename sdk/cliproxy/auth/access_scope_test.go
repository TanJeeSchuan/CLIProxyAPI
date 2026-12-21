package auth

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type scopedContinuationExecutor struct {
	*retryContractHomeExecutor
	owner string
}

func (e *scopedContinuationExecutor) ContinuationAuth(executor.Request, executor.Options) string {
	return e.owner
}

func TestScopedRetriesAndPins(t *testing.T) {
	for _, mode := range []string{"execute", "stream", "count"} {
		t.Run(mode, func(t *testing.T) {
			m := NewManager(nil, &FillFirstSelector{}, nil)
			m.SetConfig(&config.Config{})
			m.SetRetryConfig(1, 0, 3)
			fake := &scopedContinuationExecutor{retryContractHomeExecutor: &retryContractHomeExecutor{}}
			m.RegisterExecutor(fake)
			provider := fake.Identifier()
			reg := registry.GetGlobalRegistry()
			for _, id := range []string{"home-retry-a", "home-retry-aa", "home-retry-b"} {
				kind := AuthKindAPIKey
				if id == "home-retry-aa" {
					kind = AuthKindOAuth
				}
				reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: "scope/shared"}, {ID: "scope/hidden"}})
				t.Cleanup(func() { reg.UnregisterClient(id) })
				if _, err := m.Register(context.Background(), &Auth{ID: id, Provider: provider, Status: StatusActive, Attributes: map[string]string{AttributeAuthKind: kind}}); err != nil {
					t.Fatal(err)
				}
			}
			ctx := access.WithScope(context.Background(), &access.Scope{{Provider: provider, AuthKind: AuthKindAPIKey, Models: []string{"scope/sh*"}}})
			invoke := func(model string, metadata map[string]any) error {
				req := executor.Request{Model: model}
				opts := executor.Options{Metadata: metadata}
				switch mode {
				case "stream":
					stream, err := m.ExecuteStream(ctx, []string{provider}, req, opts)
					if err == nil {
						for chunk := range stream.Chunks {
							if chunk.Err != nil {
								return chunk.Err
							}
						}
					}
					return err
				case "count":
					_, err := m.ExecuteCount(ctx, []string{provider}, req, opts)
					return err
				default:
					_, err := m.Execute(ctx, []string{provider}, req, opts)
					return err
				}
			}
			fake.owner = "home-retry-aa"
			continuationErr := invoke("scope/shared", nil)
			fake.owner = ""
			for _, err := range []error{
				continuationErr,
				invoke("scope/hidden(high)", nil),
				invoke("scope/shared", map[string]any{executor.PinnedAuthMetadataKey: "home-retry-aa"}),
				invoke("scope/shared", map[string]any{executor.RequestedModelMetadataKey: "scope/hidden"}),
			} {
				var denied *executor.RequestTerminatedError
				if !errors.As(err, &denied) || denied.HTTPStatus != 403 {
					t.Fatalf("expected scope denial, got %v", err)
				}
			}
			if len(fake.Calls()) != 0 {
				t.Fatalf("blocked calls reached executor: %v", fake.Calls())
			}
			if err := invoke("scope/shared", nil); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(fake.Calls(), []string{"home-retry-a", "home-retry-b"}) {
				t.Fatalf("429 failover used %v", fake.Calls())
			}
		})
	}
}
