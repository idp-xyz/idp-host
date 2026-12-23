// Command idp-host is the IDP HOST: Agent Hosting & Coordination (ADR-0001).
//
//	idp-host [serve]                          run the API and the worker pool (default; IDP_HOST_WORKERS=0 for API only)
//	idp-host worker                           run the worker pool only (no API listener; scales independently)
//	idp-host migrate                          apply schema migrations (owner connection)
//	idp-host ensure-login USER                create/update a login role in idp_host_app;
//	                                          password from IDP_APP_DB_PASSWORD[_FILE]
//	idp-host ensure-eraser-login USER         create/update the erasure login (member of idp_host_eraser, H6);
//	                                          password from IDP_ERASER_DB_PASSWORD[_FILE]
//	idp-host purge-reasoning [-tenant ID] [-endpoint KIND|HOST]
//	                                          clear the sealed reasoning kept to be given back to a provider (D174); name a tenant, an endpoint or both
//	idp-host seed-tenant SLUG [ID]            create a tenant, print TENANT_ID=<id>
//	idp-host dev-token TENANT SUBJECT ROLE..  print a development token (dev mode only)
//	idp-host new-key                          print a random credential key (hex)
//
// Environment:
//
//	IDP_ERASER_DATABASE_URL      erasure connection (a member of idp_host_eraser; H6): conversation deletion and subject erasure; off when unset
//	IDP_HOST_ERASURE_KEY[_FILE]  32-byte key (64 hex chars) the erasure records' HMAC and sealed subject are derived from, per tenant
//	IDP_DATABASE_URL             service connection (a member of idp_host_app, never a superuser)
//	IDP_MIGRATION_DATABASE_URL   schema owner connection (migrate, ensure-login, seed-tenant)
//	IDP_HOST_LISTEN              default 127.0.0.1:8450
//	IDP_HOST_CONFIG              providers and gateways file (YAML; see internal/config)
//	IDP_HOST_WORKERS             worker goroutines (default 2; 0 = API only)
//	GOMEMLIMIT                   the Go runtime's memory limit, below the container's (768MiB of 1Gi in deploy/kubernetes). Where a model can see and images
//	                             are fetched, the HOST refuses to start when what its workers may hold of images does not fit half of it (D344)
//	IDP_HOST_INSTANCE            this replica's id (default: hostname); it names the worker's leases
//	IDP_HOST_LEASE               claim lease (default 30s)
//	IDP_HOST_MEMBER_ROLES        comma-separated roles of the people who use the HOST as themselves; only they get the knowledge tools (D68);
//	                             none set: nobody does
//	IDP_HOST_REWRITE_TIMEOUT     how long the model call that rewrites a follow-up question may take, in all (default 8s, D66);
//	IDP_HOST_CREATE_BUDGET       how long the outside calls of one run's creation may take together: token exchanges, tool catalogues, the rewrite,
//	                             the CMI (default 20s, D329); a caller must wait at least 5 s longer than this
//	IDP_HOST_OWNER_RUN_SHARE     how much of a tenant's concurrent runs one owner may have, in percent (0 to 100; default 0: no limit per owner; D320);
//	                             it overrides runs.ownerShare of the file; leave it off where one identity stands for many people
//	IDP_HOST_STOP_GRACE          on SIGTERM, how long runs in progress may finish before they are cut short (default 20s, D47);
//	                             keep it below the termination grace period of the platform
//	IDP_HOST_CREDENTIAL_KEY[_FILE]  32-byte key (64 hex chars) that encrypts delegated gateway tokens
//	IDP_DEV_MODE                 "true": HS256 development tokens, plaintext model endpoints on loopback
//	IDP_HOST_ISSUER / IDP_HOST_AUDIENCE   accepted tokens (default idp-host-dev / idp-host)
//	IDP_HOST_JWKS_URL            production keys; IDP_DEV_SECRET[_FILE] (>= 32 bytes) in dev mode instead
//	IDP_HOST_TENANT_CLAIM / IDP_HOST_ROLES_CLAIM   claims (default tenant_id / roles)
//	IDP_HOST_TLS_CERT_FILE / IDP_HOST_TLS_KEY_FILE   serve HTTPS
//	IDP_IDENTITY_CA_FILE         extra trusted CAs for the JWKS and token endpoints
//	IDP_METRICS_LISTEN           serve Prometheus metrics (/metrics) on this address; off when unset
//	IDP_LOG_LEVEL                debug | info | warn | error
//	OTEL_EXPORTER_OTLP_ENDPOINT / OTEL_EXPORTER_OTLP_TRACES_ENDPOINT / OTEL_EXPORTER_OTLP_HEADERS /
//	OTEL_EXPORTER_OTLP_CERTIFICATE / OTEL_SERVICE_NAME   OTLP/HTTP trace export (off without an endpoint)
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"idp-host/adapters/identity"
	"idp-host/adapters/providers/anthropic"
	"idp-host/adapters/providers/gemini"
	"idp-host/adapters/providers/harnessworker"
	"idp-host/adapters/providers/openai"
	"idp-host/adapters/providers/openairesponses"
	"idp-host/adapters/store/postgres"
	"idp-host/internal/a2a"
	"idp-host/internal/agent"
	"idp-host/internal/api"
	"idp-host/internal/cmiclient"
	"idp-host/internal/config"
	"idp-host/internal/credential"
	"idp-host/internal/guard"
	"idp-host/internal/harness"
	"idp-host/internal/mcpclient"
	"idp-host/internal/memfacts"
	"idp-host/internal/model"
	"idp-host/internal/observability"
	"idp-host/internal/structout"
	"idp-host/internal/transport"
	"idp-host/internal/worker"
)

var version = "0.1.0-dev"

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func secret(key string) string {
	if v := env(key, ""); v != "" {
		return v
	}
	if f := env(key+"_FILE", ""); f != "" {
		b, err := os.ReadFile(f)
		if err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return ""
}

func main() {
	log := observability.NewLogger(os.Stdout, env("IDP_LOG_LEVEL", "info"))
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(log, true)
	case "worker":
		err = serve(log, false)
	case "migrate":
		var applied []string
		applied, err = postgres.Migrate(context.Background(), env("IDP_MIGRATION_DATABASE_URL", ""))
		for _, a := range applied {
			fmt.Println("applied", a)
		}
	case "ensure-login":
		if len(os.Args) < 3 {
			err = errors.New("usage: idp-host ensure-login USER")
			break
		}
		err = postgres.EnsureLogin(context.Background(), env("IDP_MIGRATION_DATABASE_URL", ""), os.Args[2], secret("IDP_APP_DB_PASSWORD"))
	case "ensure-eraser-login":
		if len(os.Args) < 3 {
			err = errors.New("usage: idp-host ensure-eraser-login USER")
			break
		}
		err = postgres.EnsureEraserLogin(context.Background(), env("IDP_MIGRATION_DATABASE_URL", ""), os.Args[2], secret("IDP_ERASER_DB_PASSWORD"))
	case "purge-reasoning":
		// D174: clears the sealed reasoning the HOST keeps to give back to a provider, of one tenant, of one endpoint, or of both
		fs := flag.NewFlagSet("purge-reasoning", flag.ContinueOnError)
		tenant := fs.String("tenant", "", "purge this tenant's reasoning (the tenant id)")
		endpoint := fs.String("endpoint", "", "purge the reasoning of this endpoint (provider kind and host, as in openai|api.deepseek.com)")
		if err = fs.Parse(os.Args[2:]); err != nil {
			break
		}
		var res postgres.PurgeResult
		if res, err = postgres.PurgeProviderState(context.Background(), env("IDP_MIGRATION_DATABASE_URL", ""), *tenant, *endpoint); err == nil {
			fmt.Printf("purged the reasoning of %d messages\n", res.Messages)
			for ep, n := range res.ByEndpoint {
				fmt.Printf("  %s: %d\n", ep, n)
			}
		}
	case "seed-tenant":
		if len(os.Args) < 3 {
			err = errors.New("usage: idp-host seed-tenant SLUG [ID]")
			break
		}
		id := ""
		if len(os.Args) > 3 {
			id = os.Args[3]
		}
		var out string
		if out, err = postgres.SeedTenant(context.Background(), env("IDP_MIGRATION_DATABASE_URL", ""), id, os.Args[2]); err == nil {
			fmt.Println("TENANT_ID=" + out)
		}
	case "dev-token":
		if len(os.Args) < 5 || env("IDP_DEV_MODE", "false") != "true" {
			err = errors.New("usage: idp-host dev-token TENANT SUBJECT ROLE... (dev mode only)")
			break
		}
		var tok string
		tok, err = identity.DevToken([]byte(secret("IDP_DEV_SECRET")), profile(), os.Args[3], os.Args[2], os.Args[4:], 12*time.Hour)
		fmt.Println(tok)
	case "new-key":
		var b [32]byte
		_, _ = rand.Read(b[:])
		fmt.Println(hex.EncodeToString(b[:]))
	default:
		err = fmt.Errorf("unknown command %q", cmd)
	}
	if err != nil {
		log.Error(cmd+" failed", "error", err)
		os.Exit(1)
	}
}

func profile() identity.Profile {
	return identity.Profile{Issuer: env("IDP_HOST_ISSUER", "idp-host-dev"), Audience: env("IDP_HOST_AUDIENCE", "idp-host"), JWKSURL: env("IDP_HOST_JWKS_URL", ""),
		TenantClaim: env("IDP_HOST_TENANT_CLAIM", "tenant_id"), RolesClaim: env("IDP_HOST_ROLES_CLAIM", "roles")}
}

// serve runs the process: the API with a worker pool (apiEnabled), or the worker pool alone.
// serviceCredential is the HOST's own credential for a downstream audience, minted and refreshed by
// itself (ADR-0001 D36): a credential configured once keeps working, unlike a token handed over at
// deployment time, which stops working when that token expires.
func serviceCredential(a config.GatewayAuth) (*credential.Service, error) {
	tokenTLS, err := transport.ClientTLS(a.CAFile, "", "")
	if err != nil {
		return nil, err
	}
	return &credential.Service{Exchanger: &credential.Exchanger{TokenEndpoint: a.TokenEndpoint, ClientID: a.ClientID, ClientSecret: a.ClientSecret, Audience: a.Audience,
		HTTP: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil, TLSClientConfig: tokenTLS}}}}, nil
}

func serve(log *slog.Logger, apiEnabled bool) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	tp, stopTracing, err := observability.Setup("idp-host", version, log)
	if err != nil {
		return err
	}
	defer func() {
		fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = stopTracing(fctx)
	}()
	dev := env("IDP_DEV_MODE", "false") == "true"
	identityTLS, err := transport.ClientTLS(env("IDP_IDENTITY_CA_FILE", ""), "", "")
	if err != nil {
		return fmt.Errorf("IDP_IDENTITY_CA_FILE: %w", err)
	}
	identityHTTP := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil, TLSClientConfig: identityTLS}}
	prof := profile()
	var verifier *identity.Verifier
	switch {
	case !apiEnabled: // the worker authenticates nobody
	case prof.JWKSURL != "":
		verifier = identity.NewVerifier(prof, &identity.JWKS{URL: prof.JWKSURL, HTTP: identityHTTP, TTL: 10 * time.Minute, MinRefresh: 30 * time.Second})
	case dev && secret("IDP_DEV_SECRET") != "":
		if verifier, err = identity.NewDevVerifier(prof, []byte(secret("IDP_DEV_SECRET"))); err != nil {
			return err
		}
	default:
		return errors.New("configure IDP_HOST_JWKS_URL (or, in dev mode, IDP_DEV_SECRET)")
	}

	var box *credential.Box
	if k := secret("IDP_HOST_CREDENTIAL_KEY"); k != "" {
		raw, err := hex.DecodeString(k)
		if err != nil {
			return errors.New("IDP_HOST_CREDENTIAL_KEY must be 64 hex characters")
		}
		if box, err = credential.NewBox(raw); err != nil {
			return err
		}
	}
	store, err := postgres.Open(ctx, env("IDP_DATABASE_URL", ""), box)
	if err != nil {
		return err
	}
	defer store.Close()

	cfg := &config.File{}
	if path := env("IDP_HOST_CONFIG", ""); path != "" {
		if cfg, err = config.Load(path); err != nil {
			return err
		}
	}
	if store.OwnerShare, err = cfg.OwnerRunShare(env("IDP_HOST_OWNER_RUN_SHARE", "")); err != nil { // D320: the API creates runs, the worker sub-agent runs
		return err
	}
	var providers []model.Provider
	retry := map[string]model.RetryPolicy{}   // D45
	traceProviders := map[string]bool{}       // D57
	structout.Budget = cfg.ValidationBudget() // D136: the work budget of one validation
	settings := cfg.ProviderSettings()        // D127, D129: the thinking effort fragments and how each provider is asked for a structured answer
	if bad, err := store.ReleasesFailing(ctx, func(d *agent.Document) error { return model.CheckThinking(settings, d) }); err != nil {
		log.Warn("could not check the current releases against the providers' reasoning settings", "error", err)
	} else if len(bad) > 0 {
		// D192: a release compiled when its candidates could think beside tools, and one no longer can: its runs have no tools, and each says so
		log.Warn("current releases whose tools the configuration no longer allows (a candidate thinks and cannot in a request that carries tools)", "releases", bad)
	}
	for _, p := range cfg.Providers {
		if p.ReasoningRoundTrip && box == nil {
			log.Warn("provider gives its reasoning back but IDP_HOST_CREDENTIAL_KEY is not set: no reasoning is kept, and requests with tools are made with thinking off", "provider", p.Name)
		}
		retry[p.Name] = p.RetryPolicy()
		traceProviders[p.Name] = p.PropagatesTrace()
		hc, err := model.NewHTTPClient(2*time.Minute, p.CAFile)
		if err != nil {
			return fmt.Errorf("provider %s: %w", p.Name, err)
		}
		if p.Insecure && !dev {
			return fmt.Errorf("provider %s: insecure is allowed in development mode only", p.Name)
		}
		switch p.Kind {
		case model.KindOpenAI:
			prov, err := openai.New(openaiConfig(p, hc, settings[p.Name]))
			if err != nil {
				return err
			}
			providers = append(providers, prov)
		case model.KindOpenAIResponses: // ADR-0001 D331
			prov, err := openairesponses.New(responsesConfig(p, hc, settings[p.Name]))
			if err != nil {
				return err
			}
			providers = append(providers, prov)
		case "anthropic":
			prov, err := anthropic.New(anthropic.Config{Name: p.Name, BaseURL: p.BaseURL, APIKey: p.APIKey, HTTP: hc, Settings: settings[p.Name], AllowPlainHTTP: p.Insecure, IdleTimeout: p.IdleTimeout()})
			if err != nil {
				return err
			}
			providers = append(providers, prov)
		case "gemini":
			prov, err := gemini.New(gemini.Config{Name: p.Name, BaseURL: p.BaseURL, APIKey: p.APIKey, HTTP: hc, Settings: settings[p.Name], AllowPlainHTTP: p.Insecure, IdleTimeout: p.IdleTimeout()})
			if err != nil {
				return err
			}
			providers = append(providers, prov)
		case "harness-worker": // ADR-0001 D31: an external harness behind the HOST's step protocol
			prov, err := harnessworker.New(harnessworker.Config{Name: p.Name, Endpoint: p.BaseURL, APIKey: p.APIKey, HTTP: hc, AllowPlainHTTP: p.Insecure, IdleTimeout: p.IdleTimeout()})
			if err != nil {
				return err
			}
			providers = append(providers, prov)
		}
	}
	registry := model.NewRegistry(providers...)
	classifiers := map[string]guard.Classifier{}
	for _, c := range cfg.Classifiers {
		if c.Insecure && !dev {
			return fmt.Errorf("classifier %s: insecure is allowed in development mode only", c.Name)
		}
		endpoint, err := model.CheckEndpoint(c.Endpoint, c.Insecure)
		if err != nil {
			return fmt.Errorf("classifier %s: %w", c.Name, err)
		}
		hc, err := model.NewHTTPClient(10*time.Second, c.CAFile)
		if err != nil {
			return fmt.Errorf("classifier %s: %w", c.Name, err)
		}
		classifiers[c.Name] = &guard.HTTPClassifier{Name: c.Name, Endpoint: endpoint, APIKey: c.APIKey, HTTP: hc, Timeout: time.Duration(c.TimeoutSeconds) * time.Second}
	}
	var a2aClient *a2a.Client
	if len(cfg.A2APeers) > 0 {
		peers := cfg.A2APeers
		caFile := ""
		for _, p := range peers {
			if p.CAFile != "" {
				caFile = p.CAFile
			}
		}
		hc, err := model.NewHTTPClient(30*time.Second, caFile)
		if err != nil {
			return fmt.Errorf("a2aPeers: %w", err)
		}
		a2aClient = &a2a.Client{HTTP: hc, Bearer: func(cardURL string) string {
			for _, p := range peers {
				if strings.HasPrefix(cardURL, p.URLPrefix) {
					return p.APIKey
				}
			}
			return ""
		}}
	}
	gateways := map[string]*harness.Gateway{}
	gatewayAuth := map[string]api.GatewayAuth{}
	for _, g := range cfg.Gateways {
		endpoint, err := mcpclient.CheckEndpoint(g.Endpoint)
		if err != nil {
			return fmt.Errorf("gateway %s: %w", g.Name, err)
		}
		tlsCfg, err := transport.ClientTLS(g.CAFile, "", "")
		if err != nil {
			return fmt.Errorf("gateway %s: %w", g.Name, err)
		}
		var deliveries []harness.Delivery
		for _, d := range g.Deliveries {
			deliveries = append(deliveries, harness.Delivery{Stage: d.Stage, Commit: d.Commit, Discard: d.Discard})
		}
		if len(deliveries) == 0 {
			// D288: no delivery service configured: no tool of the gateway that delivers files is offered
			log.Warn("gateway has no deliveries configured: the HOST offers none of its tools that deliver files", "gateway", g.Name)
		}
		gw := &harness.Gateway{Name: g.Name, Deliveries: deliveries, Endpoint: endpoint, ExternalTools: g.ExternalTools, ConfirmTools: g.ConfirmTools, DataTools: g.DataTools, NeverResendTools: g.NeverResendTools, ParallelCalls: g.ParallelCalls, SequentialTools: g.SequentialTools, Client: &mcpclient.Client{HTTP: mcpclient.NewHTTPClient(max(60*time.Second, cfg.ToolTimeout()+5*time.Second), tlsCfg), Info: mcpclient.ClientInfo{Name: "idp-host", Version: version}}}
		auth := api.GatewayAuth{Endpoint: endpoint, Client: gw.Client} // D51: the API reads the catalogue at run creation
		switch g.Auth.Mode {
		case "static":
			gw.StaticBearer, auth.StaticBearer = g.Auth.APIKey, g.Auth.APIKey
		case "delegation":
			if box == nil {
				return fmt.Errorf("gateway %s: delegation needs IDP_HOST_CREDENTIAL_KEY", g.Name)
			}
			tokenTLS, err := transport.ClientTLS(g.Auth.CAFile, "", "")
			if err != nil {
				return fmt.Errorf("gateway %s: %w", g.Name, err)
			}
			auth.Exchanger = &credential.Exchanger{TokenEndpoint: g.Auth.TokenEndpoint, ClientID: g.Auth.ClientID, ClientSecret: g.Auth.ClientSecret, Audience: g.Auth.Audience,
				SessionBound: g.Auth.SessionBound, HTTP: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil, TLSClientConfig: tokenTLS}}}
			auth.ActorToken = g.Auth.ActorToken
			if g.Auth.SessionBound { // D38: a run renews its credential within the user's session
				gw.Refresh = auth.Exchanger.Refresh
			}
		}
		gateways[g.Name] = gw
		gatewayAuth[g.Name] = auth
	}

	var cmiClient *cmiclient.Client
	var cmiKey string
	var cmiToken func(context.Context) (string, error)
	var cmiAuth api.GatewayAuth
	if c := cfg.CMI; c != nil { // ADR-0001 D32
		endpoint, err := mcpclient.CheckEndpoint(c.Endpoint)
		if err != nil {
			return fmt.Errorf("cmi: %w", err)
		}
		hc, err := model.NewHTTPClient(10*time.Second, c.CAFile)
		if err != nil {
			return fmt.Errorf("cmi: %w", err)
		}
		cmiClient = &cmiclient.Client{Endpoint: endpoint, HTTP: hc}
		switch c.Auth.Mode {
		case "static":
			cmiKey = c.Auth.APIKey
		case "client_credentials":
			svc, err := serviceCredential(c.Auth)
			if err != nil {
				return fmt.Errorf("cmi: %w", err)
			}
			cmiToken = svc.Token
		case "delegation":
			tokenTLS, err := transport.ClientTLS(c.Auth.CAFile, "", "")
			if err != nil {
				return fmt.Errorf("cmi: %w", err)
			}
			cmiAuth = api.GatewayAuth{ActorToken: c.Auth.ActorToken, Exchanger: &credential.Exchanger{TokenEndpoint: c.Auth.TokenEndpoint, ClientID: c.Auth.ClientID, ClientSecret: c.Auth.ClientSecret, Audience: c.Auth.Audience, SessionBound: c.Auth.SessionBound,
				HTTP: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil, TLSClientConfig: tokenTLS}}}}
		}
	}
	var cmiRefresh func(context.Context, string) (*credential.Token, error)
	if cmiAuth.Exchanger != nil && cmiAuth.Exchanger.SessionBound { // D68: a run renews the member's CMI credential within the member's session
		cmiRefresh = cmiAuth.Exchanger.Refresh
	}
	router := model.NewRouter() // the question rewrite (D66) and the workers' steps learn from the same observations
	var remember *cmiclient.Remember
	if c := cfg.CMI; c != nil && c.Remember != nil && c.Remember.Enabled { // ADR-0001 D33
		r := c.Remember
		remember = &cmiclient.Remember{Client: cmiClient, Source: r.Source, Sensitivity: r.Sensitivity, TTL: time.Duration(r.TTLDays) * 24 * time.Hour, MaxChars: r.MaxChars, Mode: r.Mode}
		if f := r.Facts; f != nil && (r.Mode == "facts" || r.Mode == "both") { // HOST ADR D34
			p, ok := registry.Get(f.Provider)
			if !ok {
				return fmt.Errorf("cmi.remember.facts: provider %q is not a configured provider", f.Provider)
			}
			remember.Extractor = &memfacts.Extractor{Provider: p, Model: f.Model, MaxFacts: f.MaxFacts, Timeout: f.Timeout}
		}
		switch r.Auth.Mode {
		case "client_credentials":
			svc, err := serviceCredential(r.Auth)
			if err != nil {
				return fmt.Errorf("cmi.remember: %w", err)
			}
			remember.Key = func() (string, error) { return svc.Token(context.Background()) }
		case "static":
			key, keyFile := r.Auth.APIKey, r.Auth.APIKeyFile
			remember.Key = func() (string, error) { // the file is read per write: a refreshed token is picked up
				if keyFile == "" {
					return key, nil
				}
				b, err := os.ReadFile(keyFile)
				return strings.TrimSpace(string(b)), err
			}
		case "delegation":
			tokenTLS, err := transport.ClientTLS(r.Auth.CAFile, "", "")
			if err != nil {
				return fmt.Errorf("cmi.remember: %w", err)
			}
			remember.ActorToken = r.Auth.ActorToken
			remember.Exchanger = &credential.Exchanger{TokenEndpoint: r.Auth.TokenEndpoint, ClientID: r.Auth.ClientID, ClientSecret: r.Auth.ClientSecret, Audience: r.Auth.Audience,
				HTTP: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil, TLSClientConfig: tokenTLS}}}
		}
	}
	metrics := observability.NewMetrics()
	if ms := observability.ServeMetrics(env("IDP_METRICS_LISTEN", ""), metrics, log); ms != nil {
		defer ms.Close()
	}
	workers, _ := strconv.Atoi(env("IDP_HOST_WORKERS", "2"))
	lease, err := time.ParseDuration(env("IDP_HOST_LEASE", "30s"))
	if err != nil {
		return fmt.Errorf("IDP_HOST_LEASE: %w", err)
	}
	rewriteTimeout, err := positiveDuration("IDP_HOST_REWRITE_TIMEOUT", harness.DefaultRewriteTimeout)
	if err != nil {
		return err
	}
	createBudget, err := positiveDuration("IDP_HOST_CREATE_BUDGET", api.DefaultCreateBudget)
	if err != nil {
		return err
	}
	stopGrace, err := time.ParseDuration(env("IDP_HOST_STOP_GRACE", "20s"))
	if err != nil || stopGrace < 0 {
		return fmt.Errorf("IDP_HOST_STOP_GRACE: want a duration such as 20s, got %q", env("IDP_HOST_STOP_GRACE", ""))
	}
	if !apiEnabled && workers <= 0 {
		return errors.New("idp-host worker needs IDP_HOST_WORKERS >= 1")
	}
	// D43: the providers the operator declared to be the enterprise's own; files above the ceiling go to no other
	externalTools := map[string][]string{} // D44: tools that send content outside the enterprise, by gateway
	for _, g := range cfg.Gateways {
		if len(g.ExternalTools) > 0 {
			externalTools[g.Name] = g.ExternalTools
		}
	}
	localProviders := map[string]bool{}
	for _, p := range cfg.Providers {
		if !p.IsExternal() {
			localProviders[p.Name] = true
		}
	}
	filePolicy := api.FilePolicy{Local: localProviders, Ceiling: cfg.Files.Ceiling, ExternalTools: externalTools, Release: store.GetReleaseByDigest}
	if err := checkImageMemory(cfg, workers, debug.SetMemoryLimit(-1)); err != nil { // D344 (a negative limit only asks what it is: GOMEMLIMIT)
		return err
	}
	hostname, _ := os.Hostname()
	var wg sync.WaitGroup
	wctx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()
	if workers > 0 {
		h := &harness.Harness{Store: store, Providers: registry, Gateways: gateways, Classifiers: classifiers, A2A: a2aClient, CMI: cmiClient, CMIKey: cmiKey, CMIToken: cmiToken, CMIRefresh: cmiRefresh, Router: router, Remember: remember, Retry: retry, ModelContext: cfg.ModelContext(), ModelOutput: cfg.ModelOutput(), ProviderSettings: settings, Metrics: worker.NewMetrics(metrics), Log: log, ModelImages: cfg.ModelImages(), ToolTimeout: cfg.ToolTimeout()}
		if h.Images, err = imageConfig(cfg, filePolicy); err != nil { // D202: how the images are fetched and prepared; without files.viewUrl none is shown
			return err
		}
		if observability.Exporting() { // D57: the worker's spans are made when a collector is configured, and only then
			h.Tracer, h.TraceProviders = tp.Tracer("idp-host/worker"), traceProviders
		}
		w := &worker.Worker{ID: env("IDP_HOST_INSTANCE", hostname), Store: store, Harness: h, Concurrency: workers, Lease: lease, StopGrace: stopGrace, Log: log}
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.Run(wctx)
		}()
	}
	if !apiEnabled {
		log.Info("idp-host worker running", "instance", env("IDP_HOST_INSTANCE", hostname), "workers", workers, "providers", registry.Names(), "gateways", len(gateways))
		<-ctx.Done()
		cancelWorkers()
		wg.Wait()
		return nil
	}
	srvAPI := &api.API{OutputSettings: settings, Files: filePolicy, Store: store, Auth: verifier, Gateways: gatewayAuth, Providers: registry.Names(), Log: log, Metrics: metrics, Version: version, CMI: cmiClient, CMIKey: cmiKey, CMIToken: cmiToken, CMIAuth: cmiAuth, CreateBudget: createBudget}
	srvAPI.Surfaces = &harness.SurfaceRefresher{Gateways: gateways}             // D313: a member's refresh binds with the code and the gateways of the runs
	for _, role := range strings.Split(env("IDP_HOST_MEMBER_ROLES", ""), ",") { // D68: who may have the knowledge tools; none configured: nobody
		if role = strings.TrimSpace(role); role != "" {
			srvAPI.MemberRoles = append(srvAPI.MemberRoles, role)
		}
	}
	if cmiClient != nil { // D66: the question rewrite is a managed model call of the harness, made here for the request that creates a run
		rw := &harness.Harness{Providers: registry, Router: router, Log: log, RewriteTimeout: rewriteTimeout, Metrics: worker.NewMetrics(metrics)}
		if observability.Exporting() { // traced and measured like the workers' calls
			rw.Tracer, rw.TraceProviders = tp.Tracer("idp-host/api"), traceProviders
		}
		srvAPI.Rewriter = rw
	}
	if url := env("IDP_ERASER_DATABASE_URL", ""); url != "" { // H6: deletion and erasure run under their own database role
		var keys *postgres.ErasureKeys
		if k := secret("IDP_HOST_ERASURE_KEY"); k != "" {
			raw, err := hex.DecodeString(k)
			if err != nil {
				return errors.New("IDP_HOST_ERASURE_KEY must be 64 hex characters")
			}
			if keys, err = postgres.NewErasureKeys(raw); err != nil {
				return err
			}
		}
		er, err := postgres.OpenEraser(ctx, url, box, keys)
		if err != nil {
			return err
		}
		defer er.Close()
		er.Log = log
		if cmiClient != nil {
			// the HOST's own service credential for the CMI, by tenant (not the members' delegation, and not the reader's)
			bearer, err := cmiService(cfg.CMI, func(a config.GatewayAuth) (func(context.Context) (string, error), error) {
				if a.Mode == "static" {
					return func(context.Context) (string, error) { return a.APIKey, nil }, nil
				}
				svc, err := serviceCredential(a)
				if err != nil {
					return nil, err
				}
				return svc.Token, nil
			})
			if err != nil {
				return err
			}
			er.Redact = func(ctx context.Context, tenant, subject string, pk, refs []string) error {
				tok, err := bearer(ctx, tenant)
				if err != nil {
					return err
				}
				return cmiClient.Redact(ctx, tok, tenant, subject, pk, refs)
			}
		}
		er.Revoke = func(ctx context.Context, kind, token string) error {
			// the token is revoked at the authorization server that issued it, and only there: "cmi", or "gateway:<name>" for the gateway
			// the run's release named
			if kind == "cmi" {
				if cmiAuth.Exchanger == nil {
					return errors.New("no CMI delegation is configured")
				}
				return cmiAuth.Exchanger.Revoke(ctx, token)
			}
			name := strings.TrimPrefix(kind, "gateway:")
			a, ok := gatewayAuth[name]
			if !ok || a.Exchanger == nil {
				return fmt.Errorf("gateway %q is not configured here, so its token cannot be revoked", name)
			}
			return a.Exchanger.Revoke(ctx, token)
		}
		srvAPI.Eraser = er
		wg.Add(1)
		go func() {
			defer wg.Done()
			er.Run(wctx, 2*time.Second)
		}()
	}
	srv := &http.Server{Addr: env("IDP_HOST_LISTEN", "127.0.0.1:8450"), Handler: observability.HTTPMiddleware(tp, "idp-host/api", srvAPI.Handler()),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 0, IdleTimeout: 120 * time.Second}
	if cert := env("IDP_HOST_TLS_CERT_FILE", ""); cert != "" {
		if srv.TLSConfig, err = transport.ServerTLS(cert, env("IDP_HOST_TLS_KEY_FILE", "")); err != nil {
			return fmt.Errorf("TLS: %w", err)
		}
	}
	errc := make(chan error, 1)
	go func() {
		if srv.TLSConfig != nil {
			errc <- srv.ListenAndServeTLS("", "")
		} else {
			errc <- srv.ListenAndServe()
		}
	}()
	log.Info("idp-host listening", "addr", srv.Addr, "devMode", dev, "tls", srv.TLSConfig != nil, "workers", workers, "providers", registry.Names(), "gateways", len(gateways), "classifiers", len(classifiers))
	select {
	case err := <-errc:
		cancelWorkers()
		wg.Wait()
		return err
	case <-ctx.Done():
	}
	cancelWorkers()
	sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = srv.Shutdown(sctx)
	wg.Wait()
	return err
}

// positiveDuration reads a time limit from the environment: a duration above zero, or def when the variable is not set.
func positiveDuration(name string, def time.Duration) (time.Duration, error) {
	v := env(name, def.String())
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s: want a duration such as %s, got %q", name, def, v)
	}
	return d, nil
}

// openaiConfig is the adapter's configuration from the provider's entry (D198: the stream limit is the operator's to set).
func openaiConfig(p config.Provider, hc *http.Client, settings model.ProviderSettings) openai.Config {
	usage := true
	if p.UsageInStream != nil {
		usage = *p.UsageInStream
	}
	return openai.Config{Name: p.Name, BaseURL: p.BaseURL, APIKey: p.APIKey, HTTP: hc, UsageInStream: usage, MaxTokensField: p.MaxTokensField, ReasoningEffort: p.ReasoningEffort,
		Settings: settings, AllowPlainHTTP: p.Insecure, IdleTimeout: p.IdleTimeout(), ReasoningRoundTrip: p.ReasoningRoundTrip, MaxStreamBytes: p.MaxStreamBytes}
}

// responsesConfig is the adapter's configuration from the entry of a provider of kind openai-responses (D331).
func responsesConfig(p config.Provider, hc *http.Client, settings model.ProviderSettings) openairesponses.Config {
	return openairesponses.Config{Name: p.Name, BaseURL: p.BaseURL, APIKey: p.APIKey, HTTP: hc, Settings: settings, AllowPlainHTTP: p.Insecure, IdleTimeout: p.IdleTimeout(), MaxStreamBytes: p.MaxStreamBytes}
}
