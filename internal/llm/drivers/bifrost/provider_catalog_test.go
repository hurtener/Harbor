package bifrost

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bfschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/hurtener/Harbor/internal/identity"
	"github.com/hurtener/Harbor/internal/llm"
	"github.com/hurtener/Harbor/internal/llm/provider"
)

func TestStaticProviderDescriptorsSeparateCustomEndpointAndManualFallback(t *testing.T) {
	descriptors := StaticProviderDescriptors([]llm.CustomProviderSpec{{
		Name: "internal-gateway", BaseURL: "https://gateway.example.invalid/v1", APIKeyEnvVar: "LLM_KEY", Models: []string{"model"},
	}})
	var native, custom *provider.ProviderDescriptor
	for i := range descriptors {
		switch descriptors[i].ID {
		case "openai":
			native = &descriptors[i]
		case "internal-gateway":
			custom = &descriptors[i]
		}
	}
	if native == nil || native.CustomEndpoint != provider.SupportManual {
		t.Fatalf("native endpoint claim is too strong: %+v", native)
	}
	if custom == nil || custom.CustomEndpoint != provider.SupportSupported || custom.Discovery.State != provider.SupportSupported || !custom.Discovery.RuntimeOrigin {
		t.Fatalf("custom endpoint/runtime discovery facts missing: %+v", custom)
	}
	for _, field := range custom.CredentialFields {
		if field.Name == "api_key" && (!field.Secret || !field.Required) {
			t.Fatalf("custom credential field is not secret/required: %+v", field)
		}
	}
}

func TestMapBifrostModelDoesNotCarryProviderExtra(t *testing.T) {
	contextLength := 1000
	model := mapBifrostModel(bfschemas.Model{
		ID: "model", ContextLength: &contextLength,
		ProviderExtra:       []byte(`{"secret":"must-not-cross-adapter"}`),
		SupportedParameters: []string{"tools"},
	})
	if model.ID != "model" || model.ContextLength == nil || *model.ContextLength != 1000 {
		t.Fatalf("model facts were not mapped: %+v", model)
	}
	if model.PricingKnown {
		t.Fatal("pricing should remain unknown when omitted")
	}
}

func TestClassifyBifrostErrorUsesStableClassification(t *testing.T) {
	status := 403
	secret := "sk-secret-must-not-be-returned"
	typeName := "provider_error"
	err := classifyBifrostError(&bfschemas.BifrostError{
		Type: &typeName, StatusCode: &status,
		Error: &bfschemas.ErrorField{Message: secret},
	})
	if err == nil || err.Error() != "provider_credential_rejected" {
		t.Fatalf("unexpected classification: %v", err)
	}
	if err.Error() == secret {
		t.Fatal("provider error message leaked")
	}
}

func TestProviderCatalogCustomEndpointDiscoveryUsesBifrost(t *testing.T) {
	const envName = "HARBOR_TEST_PROVIDER_CATALOG_KEY"
	t.Setenv(envName, "catalog-test-key")
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/v1/models" {
			t.Errorf("model discovery path = %q, want /v1/models", r.URL.Path)
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Errorf("model discovery did not carry bearer authentication")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"remote-model","object":"model","owned_by":"test"}]}`))
	}))
	defer server.Close()

	catalog, err := NewProviderCatalog(llm.ConfigSnapshot{
		Provider: "internal-gateway",
		CustomProviders: []llm.CustomProviderSpec{{
			Name:         "internal-gateway",
			BaseURL:      server.URL,
			APIKeyEnvVar: envName,
			Models:       []string{"remote-model"},
			Timeout:      time.Second,
		}},
	})
	if err != nil {
		t.Fatalf("NewProviderCatalog: %v", err)
	}
	defer func() { _ = catalog.Close(context.Background()) }()

	result, err := catalog.Discover(context.Background(), provider.DiscoveryRequest{
		ProviderID: "internal-gateway", PageSize: 10, MaxPages: 1,
	})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if requests != 1 {
		t.Fatalf("model discovery requests = %d, want 1", requests)
	}
	if result.Outcome.State != provider.SupportSupported || result.Outcome.Code != "model_discovery_complete" {
		t.Fatalf("unexpected discovery outcome: %+v", result.Outcome)
	}
	if len(result.Models) != 1 || result.Models[0].ID != "internal-gateway/remote-model" || result.Models[0].Source != provider.ModelSourceDiscovered {
		t.Fatalf("unexpected discovered models: %+v", result.Models)
	}
}

func TestProviderCatalog_ValidateSharesRouteProbeAcrossAgents(t *testing.T) {
	catalog, resolver, upstream := newRouteProbeTestCatalog(t, 3, 0)
	agentA := routeProbeTestContext(t, "agent-a", 1)
	agentB := routeProbeTestContext(t, "agent-b", 1)
	for _, ctx := range []context.Context{agentA, agentB} {
		result := catalog.Validate(ctx, provider.ValidationRequest{})
		if result.Outcome.State != provider.SupportSupported || result.Route == nil || !result.Route.Ready {
			t.Fatalf("Validate: %+v", result)
		}
	}
	if upstream.Load() != 1 || resolver.resolveCalls.Load() != 2 {
		t.Fatalf("validations called upstream %d times and resolver %d times, want 1 and 2",
			upstream.Load(), resolver.resolveCalls.Load())
	}

	discovery, err := catalog.Discover(agentB, provider.DiscoveryRequest{PageSize: 1, MaxPages: 1})
	if err != nil || discovery.Outcome.State != provider.SupportSupported || upstream.Load() != 2 {
		t.Fatalf("Discover: outcome=%+v err=%v upstream=%d", discovery.Outcome, err, upstream.Load())
	}
	denied := catalog.Validate(routeProbeTestContext(t, "agent-c", 1), provider.ValidationRequest{})
	if denied.Outcome.Code != "provider_route_unavailable" || upstream.Load() != 2 {
		t.Fatalf("rejected resolution reused the probe: outcome=%+v upstream=%d", denied.Outcome, upstream.Load())
	}
}

func TestProviderCatalog_ValidateProbesChangedGenerationAndRetriesFailure(t *testing.T) {
	catalog, _, upstream := newRouteProbeTestCatalog(t, 0, 2)
	beforeRotation := routeProbeTestContext(t, "agent-a", 1)
	afterRotation := routeProbeTestContext(t, "agent-a", 2)
	if result := catalog.Validate(beforeRotation, provider.ValidationRequest{}); result.Outcome.State != provider.SupportSupported {
		t.Fatalf("first Validate: %+v", result)
	}
	if result := catalog.Validate(afterRotation, provider.ValidationRequest{}); result.Outcome.State == provider.SupportSupported || upstream.Load() != 2 {
		t.Fatalf("changed generation: outcome=%+v upstream=%d", result.Outcome, upstream.Load())
	}
	if result := catalog.Validate(afterRotation, provider.ValidationRequest{}); result.Outcome.State != provider.SupportSupported || upstream.Load() != 3 {
		t.Fatalf("retried Validate: outcome=%+v upstream=%d", result.Outcome, upstream.Load())
	}
}

func newRouteProbeTestCatalog(t *testing.T, revokedAfter, failProbe int64) (*ProviderCatalog, *rotatingRouteResolver, *atomic.Int64) {
	t.Helper()
	var upstream atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("model probe path = %q, want /v1/models", r.URL.Path)
		}
		if upstream.Add(1) == failProbe {
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"route-model","object":"model"}]}`))
	}))
	t.Cleanup(server.Close)
	endpoint, digest, err := llm.NormalizeProviderEndpoint(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	resolver := &rotatingRouteResolver{revokedAfter: revokedAfter, selected: llm.SelectedProviderRoute{
		Provider: "openai", Model: "route-model", KeyName: "route key",
		Endpoint: &llm.ProviderEndpointBinding{Kind: llm.ProviderEndpointOpenAICompatible, Value: endpoint, Digest: digest},
	}}
	catalog, err := NewProviderCatalogWithDeps(
		llm.ConfigSnapshot{Provider: "openai", CredentialSource: "remote"},
		llm.Deps{ProviderRoute: llm.ProviderRouteConfig{Resolver: resolver}},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Close(context.Background()) })
	return catalog, resolver, &upstream
}

func routeProbeTestContext(t *testing.T, agentID string, credentialGeneration uint64) context.Context {
	t.Helper()
	ctx, err := identity.With(t.Context(), identity.Identity{TenantID: "tenant", UserID: "user", SessionID: "session"})
	if err != nil {
		t.Fatal(err)
	}
	return llm.WithTrustedProviderRoute(ctx, llm.TrustedProviderRouteContext{
		RuntimeID: "runtime", EffectiveAgentID: agentID, TaskID: "task", Purpose: llm.ProviderRoutePurposePosture,
		Route: llm.ProviderRoute{
			RouteID: "route", RouteGeneration: 1, ProviderConnectionID: "connection",
			ProviderConnectionGeneration: 1, CredentialAssetGeneration: credentialGeneration, ModelSelector: "fast",
		},
	})
}

func TestProviderCatalogConcurrentReuse(t *testing.T) {
	const envName = "HARBOR_TEST_PROVIDER_CATALOG_REUSE_KEY"
	t.Setenv(envName, "catalog-reuse-key")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("model discovery path = %q, want /v1/models", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"reuse-model","object":"model"}]}`))
	}))
	defer server.Close()

	catalog, err := NewProviderCatalog(llm.ConfigSnapshot{
		Provider: "reuse-gateway",
		CustomProviders: []llm.CustomProviderSpec{{
			Name: "reuse-gateway", BaseURL: server.URL, APIKeyEnvVar: envName,
			Models: []string{"reuse-model"}, Timeout: time.Second,
		}},
	})
	if err != nil {
		t.Fatalf("NewProviderCatalog: %v", err)
	}
	defer func() { _ = catalog.Close(context.Background()) }()

	const invocations = 100
	var wg sync.WaitGroup
	errs := make(chan error, invocations)
	for range invocations {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if descriptors := catalog.Descriptors(context.Background()); len(descriptors) != len(bfschemas.StandardProviders)+1 {
				errs <- fmt.Errorf("descriptor count = %d", len(descriptors))
				return
			}
			result, discoverErr := catalog.Discover(context.Background(), provider.DiscoveryRequest{
				ProviderID: "reuse-gateway", PageSize: 10, MaxPages: 1,
			})
			if discoverErr != nil {
				errs <- discoverErr
				return
			}
			if result.Outcome.State != provider.SupportSupported || len(result.Models) != 1 {
				errs <- fmt.Errorf("unexpected reuse result: %+v", result.Outcome)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
