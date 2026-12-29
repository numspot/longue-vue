package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/sthalbert/longue-vue/internal/api"
	"github.com/sthalbert/longue-vue/internal/auth"
	"github.com/sthalbert/longue-vue/internal/store"
)

const (
	testIssuerNew = "https://new.example.com"
	testIssuerOld = "https://old.example.com"
)

type rekeyCall struct {
	current string
	legacy  []string
}

// fakeIssuerStore records the calls made by migrateLegacyOIDCIssuers and
// returns canned values.
type fakeIssuerStore struct {
	rekeyed  []store.RekeyedIdentity
	rekeyErr error
	counts   []store.IssuerCount
	countErr error
	auditErr error

	rekeyCalls []rekeyCall
	countCalls int
	audits     []api.AuditEventInsert
}

func (f *fakeIssuerStore) RekeyIdentityIssuers(_ context.Context, current string, legacy []string) ([]store.RekeyedIdentity, error) {
	f.rekeyCalls = append(f.rekeyCalls, rekeyCall{current: current, legacy: legacy})
	return f.rekeyed, f.rekeyErr
}

func (f *fakeIssuerStore) CountIdentitiesByIssuer(context.Context) ([]store.IssuerCount, error) {
	f.countCalls++
	return f.counts, f.countErr
}

//nolint:gocritic // hugeParam: mirrors the store method signature
func (f *fakeIssuerStore) InsertAuditEvent(_ context.Context, in api.AuditEventInsert) error {
	f.audits = append(f.audits, in)
	return f.auditErr
}

func testOIDCProvider(legacy ...string) *auth.OIDCProvider {
	return auth.NewOIDCProviderFromTestParts(&auth.OIDCConfig{
		Issuer:        testIssuerNew,
		LegacyIssuers: legacy,
	}, nil)
}

// captureLogs redirects the default slog logger to a buffer for the test and
// returns a function that decodes the records written so far, without their
// timestamp.
func captureLogs(t *testing.T) func() []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func() []map[string]any {
		t.Helper()
		var out []map[string]any
		dec := json.NewDecoder(bytes.NewReader(buf.Bytes()))
		for dec.More() {
			var rec map[string]any
			if err := dec.Decode(&rec); err != nil {
				t.Fatalf("decode log record: %v", err)
			}
			delete(rec, "time")
			out = append(out, rec)
		}
		return out
	}
}

// newDiscoveryServer serves an OpenID discovery document whose issuer is the
// server's own URL, which is all NewOIDCProvider needs to resolve it.
func newDiscoveryServer(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q,"jwks_uri":%q}`,
			srv.URL, srv.URL+"/auth", srv.URL+"/token", srv.URL+"/keys")
	}))
	t.Cleanup(srv.Close)
	return srv
}

func oidcConfigFor(issuer string, legacy ...string) *auth.OIDCConfig {
	return &auth.OIDCConfig{
		Issuer:        issuer,
		ClientID:      "longue-vue",
		RedirectURL:   "https://longue-vue.example.com/v1/auth/oidc/callback",
		LegacyIssuers: legacy,
	}
}

func assertStoreUntouched(t *testing.T, f *fakeIssuerStore) {
	t.Helper()
	if len(f.rekeyCalls) != 0 || f.countCalls != 0 || len(f.audits) != 0 {
		t.Errorf("store was called: rekey=%d count=%d audit=%d, want none",
			len(f.rekeyCalls), f.countCalls, len(f.audits))
	}
}

func twoRekeyed() []store.RekeyedIdentity {
	return []store.RekeyedIdentity{
		{UserID: uuid.New(), Subject: "sub-jane", FromIssuer: testIssuerOld},
		{UserID: uuid.New(), Subject: "sub-bob", FromIssuer: testIssuerOld},
	}
}

func TestParseLegacyIssuers(t *testing.T) {
	const a, b = "https://a.example.com", "https://b.example.com"
	tests := []struct {
		name string
		raw  string
		want []string
	}{
		{"empty", "", nil},
		{"single", a, []string{a}},
		{"spaces and trailing comma", " " + a + " , " + b + " ,", []string{a, b}},
		{"duplicate", a + "," + a, []string{a}},
		{"current issuer dropped", testIssuerNew + "," + a, []string{a}},
		{"order kept", b + "," + a, []string{b, a}},
		{"only separators", ",, ,", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseLegacyIssuers(tc.raw, testIssuerNew)
			if !slices.Equal(got, tc.want) || (tc.want == nil) != (got == nil) {
				t.Errorf("parseLegacyIssuers(%q) = %#v, want %#v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestForeignIssuerFindings(t *testing.T) {
	counts := []store.IssuerCount{
		{Issuer: testIssuerNew, Count: 5},
		{Issuer: testIssuerOld, Count: 2},
		{Issuer: testIssuerOld + "/", Count: 3},
	}
	got := foreignIssuerFindings(counts, testIssuerNew, []string{testIssuerOld})
	want := []issuerFinding{
		{Issuer: testIssuerOld, Count: 2, Declared: true},
		{Issuer: testIssuerOld + "/", Count: 3, Declared: false},
	}
	if !slices.Equal(got, want) {
		t.Errorf("findings = %+v, want %+v", got, want)
	}

	onlyCurrent := foreignIssuerFindings(counts[:1], testIssuerNew, []string{testIssuerOld})
	if len(onlyCurrent) != 0 {
		t.Errorf("findings with only the current issuer = %+v, want none", onlyCurrent)
	}
}

func TestMigrateLegacyOIDCIssuers_NilProvider(t *testing.T) {
	f := &fakeIssuerStore{}
	if err := migrateLegacyOIDCIssuers(t.Context(), f, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	assertStoreUntouched(t, f)
}

func TestMigrateLegacyOIDCIssuers_NoLegacyDeclared(t *testing.T) {
	f := &fakeIssuerStore{counts: []store.IssuerCount{{Issuer: testIssuerOld, Count: 4}}}
	if err := migrateLegacyOIDCIssuers(t.Context(), f, testOIDCProvider()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if len(f.rekeyCalls) != 0 {
		t.Errorf("rekey called %d times without a declared legacy issuer", len(f.rekeyCalls))
	}
	if f.countCalls != 1 {
		t.Errorf("count called %d times, want 1", f.countCalls)
	}
	if len(f.audits) != 0 {
		t.Errorf("audit events = %d, want 0", len(f.audits))
	}
}

func TestMigrateLegacyOIDCIssuers_RekeysAndAudits(t *testing.T) {
	rekeyed := twoRekeyed()
	f := &fakeIssuerStore{rekeyed: rekeyed}
	if err := migrateLegacyOIDCIssuers(t.Context(), f, testOIDCProvider(testIssuerOld)); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	if len(f.rekeyCalls) != 1 {
		t.Fatalf("rekey called %d times, want 1", len(f.rekeyCalls))
	}
	if c := f.rekeyCalls[0]; c.current != testIssuerNew || !slices.Equal(c.legacy, []string{testIssuerOld}) {
		t.Errorf("rekey called with (%q, %v)", c.current, c.legacy)
	}

	if len(f.audits) != len(rekeyed) {
		t.Fatalf("audit events = %d, want %d", len(f.audits), len(rekeyed))
	}
	for i, ev := range f.audits {
		r := rekeyed[i]
		if ev.ID == uuid.Nil || ev.OccurredAt.IsZero() {
			t.Errorf("event %d: id=%s occurred_at=%s, want both set", i, ev.ID, ev.OccurredAt)
		}
		want := api.AuditEventInsert{
			ID:           ev.ID,
			OccurredAt:   ev.OccurredAt,
			ActorKind:    "system",
			Action:       "auth.oidc_identity_rekeyed",
			ResourceType: "user",
			ResourceID:   r.UserID.String(),
			Source:       "system",
			Details: map[string]any{
				"from_issuer": r.FromIssuer,
				"to_issuer":   testIssuerNew,
				"subject":     r.Subject,
			},
		}
		if !reflect.DeepEqual(ev, want) {
			t.Errorf("event %d = %+v, want %+v", i, ev, want)
		}
	}
}

func TestMigrateLegacyOIDCIssuers_NothingLeft(t *testing.T) {
	f := &fakeIssuerStore{
		rekeyed: []store.RekeyedIdentity{},
		counts:  []store.IssuerCount{{Issuer: testIssuerNew, Count: 7}},
	}
	logs := captureLogs(t)
	if err := migrateLegacyOIDCIssuers(t.Context(), f, testOIDCProvider(testIssuerOld)); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if len(f.audits) != 0 {
		t.Errorf("audit events = %d, want 0", len(f.audits))
	}
	// Leaving the setting in place after the migration must stay silent.
	if got := logs(); len(got) != 0 {
		t.Errorf("log records = %v, want none", got)
	}
}

func TestMigrateLegacyOIDCIssuers_ReportsWhatMovedAndWhatIsLeft(t *testing.T) {
	const nearMiss = testIssuerOld + "/"
	f := &fakeIssuerStore{
		rekeyed: []store.RekeyedIdentity{{UserID: uuid.New(), Subject: "sub-bob", FromIssuer: testIssuerOld}},
		counts: []store.IssuerCount{
			{Issuer: testIssuerNew, Count: 5},
			{Issuer: testIssuerOld, Count: 2},
			{Issuer: nearMiss, Count: 3},
		},
	}
	logs := captureLogs(t)
	if err := migrateLegacyOIDCIssuers(t.Context(), f, testOIDCProvider(testIssuerOld)); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	got := logs()
	want := []map[string]any{
		{
			"level": "INFO", "msg": "oidc: legacy identities re-keyed",
			"from_issuer": testIssuerOld, "to_issuer": testIssuerNew, "count": float64(1),
		},
		{
			"level": "WARN",
			"msg": "oidc: identities left under a declared legacy issuer " +
				"because their subject already exists under the configured issuer",
			"issuer": testIssuerOld, "count": float64(2),
			"hint": "duplicate accounts need manual cleanup, see docs/authentication.md, section Changing the OIDC issuer",
		},
		{
			"level":  "WARN",
			"msg":    "oidc: identities are stored under an issuer that is neither configured nor declared as legacy",
			"issuer": nearMiss, "count": float64(3),
			"hint": "if the configured issuer preserved subject identifiers, " +
				"add this value to LONGUE_VUE_OIDC_LEGACY_ISSUERS and restart",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("log records =\n%v\nwant\n%v", got, want)
	}
}

func TestMigrateLegacyOIDCIssuers_RekeyErrorAborts(t *testing.T) {
	errBoom := errors.New("boom")
	f := &fakeIssuerStore{rekeyErr: errBoom}
	err := migrateLegacyOIDCIssuers(t.Context(), f, testOIDCProvider(testIssuerOld))
	if !errors.Is(err, errBoom) {
		t.Fatalf("migrate error = %v, want it to wrap %v", err, errBoom)
	}
	if len(f.audits) != 0 {
		t.Errorf("audit events = %d, want 0", len(f.audits))
	}
	if f.countCalls != 0 {
		t.Errorf("count called %d times after a rekey failure, want 0", f.countCalls)
	}
}

func TestMigrateLegacyOIDCIssuers_AuditFailureDoesNotAbort(t *testing.T) {
	f := &fakeIssuerStore{rekeyed: twoRekeyed(), auditErr: errors.New("audit down")}
	if err := migrateLegacyOIDCIssuers(t.Context(), f, testOIDCProvider(testIssuerOld)); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if len(f.audits) != 2 {
		t.Errorf("audit inserts attempted = %d, want 2", len(f.audits))
	}
}

func TestMigrateLegacyOIDCIssuers_CountErrorDoesNotAbort(t *testing.T) {
	f := &fakeIssuerStore{countErr: errors.New("count down")}
	if err := migrateLegacyOIDCIssuers(t.Context(), f, testOIDCProvider(testIssuerOld)); err != nil {
		t.Fatalf("migrate: %v", err)
	}
}

func TestInitOIDC_ResolvedIssuerRunsTheLegacyStep(t *testing.T) {
	srv := newDiscoveryServer(t)
	f := &fakeIssuerStore{}
	provider, err := initOIDC(t.Context(), f, oidcConfigFor(srv.URL, testIssuerOld))
	if err != nil {
		t.Fatalf("initOIDC: %v", err)
	}
	if provider == nil {
		t.Fatal("initOIDC returned no provider for a resolvable issuer")
	}
	if len(f.rekeyCalls) != 1 {
		t.Fatalf("rekey called %d times, want 1", len(f.rekeyCalls))
	}
	if c := f.rekeyCalls[0]; c.current != srv.URL || !slices.Equal(c.legacy, []string{testIssuerOld}) {
		t.Errorf("rekey called with (%q, %v)", c.current, c.legacy)
	}
}

func TestInitOIDC_UnresolvableIssuerTouchesNoIdentity(t *testing.T) {
	// The issuer answers, but serves no discovery document: a mistyped URL.
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	f := &fakeIssuerStore{}
	provider, err := initOIDC(t.Context(), f, oidcConfigFor(srv.URL, testIssuerOld))
	if err == nil {
		t.Fatal("initOIDC succeeded with an unresolvable issuer")
	}
	if provider != nil {
		t.Errorf("provider = %v, want nil", provider)
	}
	assertStoreUntouched(t, f)
}

func TestInitOIDC_DisabledTouchesNoIdentity(t *testing.T) {
	f := &fakeIssuerStore{}
	provider, err := initOIDC(t.Context(), f, &auth.OIDCConfig{LegacyIssuers: []string{testIssuerOld}})
	if err != nil {
		t.Fatalf("initOIDC: %v", err)
	}
	if provider != nil {
		t.Errorf("provider = %v, want nil when OIDC is disabled", provider)
	}
	assertStoreUntouched(t, f)
}
