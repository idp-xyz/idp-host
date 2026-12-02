package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"idp-host/internal/config"
)

// cmiService resolves the HOST's own credential for the CMI's HOST route (redactions after a conversation deletion or a subject erasure), by
// tenant: the CMI takes the tenant from the token, so a deployment with several tenants needs a token per tenant. Order: cmi.service.tenants
// for the tenant, else cmi.service.auth, else the credential of cmi.remember.auth (the HOST's service account) when it is client_credentials
// or static, else cmi.auth when that is static or client_credentials (the kind configuration). The delegation the members' calls use is never one. It fails when there is no credential at all, so that the HOST refuses to start
// with deletion or erasure enabled and a CMI configured but nothing to call it with. A tenant for which there is none is an error at the
// time of the call (the outbox retries it with backoff; it is never counted as done and never sent with an empty bearer).
func cmiService(c *config.CMI, mint func(config.GatewayAuth) (func(context.Context) (string, error), error)) (func(ctx context.Context, tenant string) (string, error), error) {
	usable := func(a config.GatewayAuth) bool { return a.Mode == "client_credentials" || a.Mode == "static" }
	var def func(context.Context) (string, error)
	byTenant := map[string]func(context.Context) (string, error){}
	var err error
	if c.Service != nil {
		if usable(c.Service.Auth) {
			if def, err = mint(c.Service.Auth); err != nil {
				return nil, fmt.Errorf("cmi.service.auth: %w", err)
			}
		}
		for tenant, a := range c.Service.Tenants {
			if !usable(a) {
				return nil, fmt.Errorf("cmi.service.tenants.%s: the service credential must be client_credentials or static", tenant)
			}
			if byTenant[strings.ToLower(tenant)], err = mint(a); err != nil {
				return nil, fmt.Errorf("cmi.service.tenants.%s: %w", tenant, err)
			}
		}
	}
	if def == nil && c.Remember != nil && c.Remember.Enabled && usable(c.Remember.Auth) {
		if def, err = mint(c.Remember.Auth); err != nil {
			return nil, fmt.Errorf("cmi.remember.auth: %w", err)
		}
	}
	if def == nil && usable(c.Auth) { // the kind configuration: cmi.auth static, no remember
		if def, err = mint(c.Auth); err != nil {
			return nil, fmt.Errorf("cmi.auth: %w", err)
		}
	}
	if def == nil && len(byTenant) == 0 {
		return nil, errors.New("deletion and erasure need the HOST's service credential for the CMI (cmi.service, or cmi.remember.auth or cmi.auth as client_credentials or static): the CMI is configured and the members' delegation cannot call its HOST route")
	}
	return func(ctx context.Context, tenant string) (string, error) {
		if f, ok := byTenant[strings.ToLower(tenant)]; ok {
			return f(ctx)
		}
		if def != nil {
			return def(ctx)
		}
		return "", errors.New("no CMI service credential is configured for this tenant")
	}, nil
}
