package main

import (
	"context"
	"strings"
	"testing"

	"idp-host/internal/config"
)

func staticMint(a config.GatewayAuth) (func(context.Context) (string, error), error) {
	return func(context.Context) (string, error) { return "tok:" + a.ClientID + a.APIKey, nil }, nil
}

// H6 review: the redactions are made with the HOST's own service credential (static or client_credentials), never with the delegation
// the members' calls use, and per tenant. With CMI configured and no such credential the HOST must refuse to start with deletion or erasure on.
func TestTheCMIServiceCredentialIsResolvedPerTenantAndRequiredOtherwise(t *testing.T) {
	delegation := config.GatewayAuth{Mode: "delegation", ClientID: "idp-host"}
	svc := config.GatewayAuth{Mode: "client_credentials", ClientID: "idp-host-svc"}

	// delegation everywhere (the platform's mode) and nothing else: refused
	if _, err := cmiService(&config.CMI{Auth: delegation, Remember: &config.Remember{Enabled: true, Auth: delegation}}, staticMint); err == nil || !strings.Contains(err.Error(), "service credential") {
		t.Fatalf("delegation only: %v", err)
	}
	if _, err := cmiService(&config.CMI{Auth: delegation}, staticMint); err == nil {
		t.Fatal("no credential at all: must be refused")
	}
	// the remember writer identity (idp-host-svc) is the default
	f, err := cmiService(&config.CMI{Auth: delegation, Remember: &config.Remember{Enabled: true, Auth: svc}}, staticMint)
	if err != nil {
		t.Fatal(err)
	}
	for _, tenant := range []string{"t1", "t2"} {
		if tok, err := f(context.Background(), tenant); err != nil || tok != "tok:idp-host-svc" {
			t.Errorf("%s: %q %v", tenant, tok, err)
		}
	}
	// a dedicated cmi.service with a default and one tenant of its own
	f, err = cmiService(&config.CMI{Auth: delegation, Remember: &config.Remember{Enabled: true, Auth: svc},
		Service: &config.CMIService{Auth: config.GatewayAuth{Mode: "static", APIKey: "k0"}, Tenants: map[string]config.GatewayAuth{"t1": {Mode: "static", APIKey: "k1"}}}}, staticMint)
	if err != nil {
		t.Fatal(err)
	}
	if tok, _ := f(context.Background(), "t1"); tok != "tok:k1" {
		t.Errorf("t1: %q", tok)
	}
	if tok, _ := f(context.Background(), "T2"); tok != "tok:k0" {
		t.Errorf("t2 falls back to the default: %q", tok)
	}
	// tenants only, no default: a tenant that is not listed has no credential, which is an error and not an empty bearer
	f, err = cmiService(&config.CMI{Auth: delegation, Service: &config.CMIService{Tenants: map[string]config.GatewayAuth{"t1": {Mode: "static", APIKey: "k1"}}}}, staticMint)
	if err != nil {
		t.Fatal(err)
	}
	if tok, err := f(context.Background(), "t2"); err == nil || tok != "" {
		t.Errorf("an unlisted tenant: %q %v", tok, err)
	}
	if tok, err := f(context.Background(), "t1"); err != nil || tok != "tok:k1" {
		t.Errorf("t1: %q %v", tok, err)
	}
}

// cmi.auth in static or client_credentials mode (the kind config) is the last fallback.
func TestTheCMIAuthIsTheLastFallbackOfTheServiceCredential(t *testing.T) {
	f, err := cmiService(&config.CMI{Auth: config.GatewayAuth{Mode: "static", APIKey: "kk"}}, staticMint)
	if err != nil {
		t.Fatal(err)
	}
	if tok, err := f(context.Background(), "t1"); err != nil || tok != "tok:kk" {
		t.Fatalf("%q %v", tok, err)
	}
	if _, err := cmiService(&config.CMI{Auth: config.GatewayAuth{Mode: "delegation"}}, staticMint); err == nil {
		t.Fatal("delegation is not a service credential")
	}
}
