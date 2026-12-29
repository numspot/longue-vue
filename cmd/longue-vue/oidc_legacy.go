package main

// Startup handling of an OIDC issuer change (ADR-0046): identities stored
// under an operator-declared previous issuer are moved to the configured
// one, and identities left under any other issuer are reported.

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/sthalbert/longue-vue/internal/api"
	"github.com/sthalbert/longue-vue/internal/auth"
	"github.com/sthalbert/longue-vue/internal/store"
)

// Startup warnings about identities stored under another issuer.
const (
	msgUndeclaredIssuer = "oidc: identities are stored under an issuer " +
		"that is neither configured nor declared as legacy"
	hintUndeclaredIssuer = "if the configured issuer preserved subject identifiers, " +
		"add this value to LONGUE_VUE_OIDC_LEGACY_ISSUERS and restart"

	msgLegacyLeftover = "oidc: identities left under a declared legacy issuer " +
		"because their subject already exists under the configured issuer"
	hintLegacyLeftover = "duplicate accounts need manual cleanup, " +
		"see docs/authentication.md, section Changing the OIDC issuer"
)

// identityIssuerStore is the store surface the legacy-issuer step needs.
type identityIssuerStore interface {
	RekeyIdentityIssuers(ctx context.Context, current string, legacy []string) ([]store.RekeyedIdentity, error)
	CountIdentitiesByIssuer(ctx context.Context) ([]store.IssuerCount, error)
	InsertAuditEvent(ctx context.Context, in api.AuditEventInsert) error
}

// issuerFinding describes identities stored under an issuer other than the
// configured one.
type issuerFinding struct {
	Issuer   string
	Count    int
	Declared bool // true: declared legacy issuer with leftovers; false: undeclared issuer
}

// parseLegacyIssuers parses LONGUE_VUE_OIDC_LEGACY_ISSUERS: a comma-separated
// list, trimmed, without empty or duplicate entries, in declared order. An
// entry equal to the configured issuer is ignored. Issuer strings are kept
// verbatim because stored identities are matched exactly.
func parseLegacyIssuers(raw, current string) []string {
	var out []string
	for entry := range strings.SplitSeq(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" || slices.Contains(out, entry) {
			continue
		}
		if entry == current {
			slog.Warn("oidc: legacy issuer equals the configured issuer, ignored", slog.String("issuer", entry))
			continue
		}
		out = append(out, entry)
	}
	return out
}

// foreignIssuerFindings lists the issuers other than the configured one
// that still hold identities, in input order.
func foreignIssuerFindings(counts []store.IssuerCount, current string, legacy []string) []issuerFinding {
	var out []issuerFinding
	for _, c := range counts {
		if c.Issuer == current {
			continue
		}
		out = append(out, issuerFinding{
			Issuer:   c.Issuer,
			Count:    c.Count,
			Declared: slices.Contains(legacy, c.Issuer),
		})
	}
	return out
}

// initOIDC resolves the OIDC provider and then runs the legacy-issuer step.
// The order matters: an issuer that is mistyped or unreachable fails startup
// here, before any stored identity is rewritten.
func initOIDC(ctx context.Context, s identityIssuerStore, cfg *auth.OIDCConfig) (*auth.OIDCProvider, error) {
	provider, err := maybeInitOIDC(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := migrateLegacyOIDCIssuers(ctx, s, provider); err != nil {
		return nil, err
	}
	return provider, nil
}

// migrateLegacyOIDCIssuers re-keys the identities stored under the declared
// legacy issuers to the configured issuer, writes one audit event per moved
// identity, and reports the identities that remain under another issuer.
//
// It runs after the provider has been resolved, so a mistyped or unreachable
// issuer fails startup before any identity is rewritten. A nil provider
// (OIDC disabled) is a no-op. A re-key failure is returned so startup
// aborts; audit and report failures are logged and do not abort.
func migrateLegacyOIDCIssuers(ctx context.Context, s identityIssuerStore, provider *auth.OIDCProvider) error {
	if provider == nil {
		return nil
	}
	current := provider.Config.Issuer
	legacy := provider.Config.LegacyIssuers

	if len(legacy) > 0 {
		rekeyed, err := s.RekeyIdentityIssuers(ctx, current, legacy)
		if err != nil {
			return fmt.Errorf("rekey oidc identities: %w", err)
		}
		auditRekeyedIdentities(ctx, s, current, rekeyed)
		logRekeyedIdentities(current, legacy, rekeyed)
	}

	counts, err := s.CountIdentitiesByIssuer(ctx)
	if err != nil {
		slog.Warn("oidc: could not check stored identity issuers", slog.Any("error", err))
		return nil
	}
	for _, f := range foreignIssuerFindings(counts, current, legacy) {
		if f.Declared {
			slog.Warn(msgLegacyLeftover,
				slog.String("issuer", f.Issuer),
				slog.Int("count", f.Count),
				slog.String("hint", hintLegacyLeftover),
			)
			continue
		}
		slog.Warn(msgUndeclaredIssuer,
			slog.String("issuer", f.Issuer),
			slog.Int("count", f.Count),
			slog.String("hint", hintUndeclaredIssuer),
		)
	}
	return nil
}

// auditRekeyedIdentities writes one system audit event per moved identity.
// Best effort, like the admin-rescue event: the re-key is already committed.
func auditRekeyedIdentities(ctx context.Context, s identityIssuerStore, current string, rekeyed []store.RekeyedIdentity) {
	for _, r := range rekeyed {
		if err := s.InsertAuditEvent(ctx, api.AuditEventInsert{
			ID:           uuid.New(),
			OccurredAt:   time.Now().UTC(),
			ActorKind:    "system",
			Action:       "auth.oidc_identity_rekeyed",
			ResourceType: "user",
			ResourceID:   r.UserID.String(),
			Source:       "system",
			Details: map[string]any{
				"from_issuer": r.FromIssuer,
				"to_issuer":   current,
				"subject":     r.Subject,
			},
		}); err != nil {
			slog.Error("audit insert for oidc identity rekey failed",
				slog.Any("error", err),
				slog.String("user_id", r.UserID.String()),
			)
		}
	}
}

// logRekeyedIdentities logs one line per legacy issuer that moved at least
// one identity, in declared order.
func logRekeyedIdentities(current string, legacy []string, rekeyed []store.RekeyedIdentity) {
	for _, from := range legacy {
		n := 0
		for _, r := range rekeyed {
			if r.FromIssuer == from {
				n++
			}
		}
		if n == 0 {
			continue
		}
		slog.Info("oidc: legacy identities re-keyed",
			slog.String("from_issuer", from),
			slog.String("to_issuer", current),
			slog.Int("count", n),
		)
	}
}
