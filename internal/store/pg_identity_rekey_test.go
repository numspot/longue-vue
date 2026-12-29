package store

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/sthalbert/longue-vue/internal/api"
	"github.com/sthalbert/longue-vue/internal/auth"
)

const (
	issOld  = "https://old.example.com/realms/master"
	issOld2 = "https://older.example.com"
	issNew  = "https://new.example.com/realms/internal"

	subJane = "sub-jane"
)

// seedIdentity creates a shadow user linked to (issuer, subject).
func seedIdentity(t *testing.T, pg *PG, username, issuer, subject string) api.User {
	t.Helper()
	u, err := pg.CreateUserWithIdentity(t.Context(),
		api.UserInsert{
			Username:     username,
			PasswordHash: "$argon2id$shadow$oidc",
			Role:         auth.RoleViewer,
		},
		api.UserIdentityInsert{Issuer: issuer, Subject: subject},
	)
	if err != nil {
		t.Fatalf("seed identity %s: %v", username, err)
	}
	return u
}

// wantIdentityUser asserts that (issuer, subject) resolves to the given user.
func wantIdentityUser(t *testing.T, pg *PG, issuer, subject string, want uuid.UUID) api.User {
	t.Helper()
	got, err := pg.GetUserByIdentity(t.Context(), issuer, subject)
	if err != nil {
		t.Fatalf("get by identity (%s, %s): %v", issuer, subject, err)
	}
	if *got.Id != want {
		t.Fatalf("identity (%s, %s) resolves to user %s, want %s", issuer, subject, *got.Id, want)
	}
	return got
}

// wantNoIdentity asserts that (issuer, subject) resolves to no active user.
func wantNoIdentity(t *testing.T, pg *PG, issuer, subject string) {
	t.Helper()
	if _, err := pg.GetUserByIdentity(t.Context(), issuer, subject); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("get by identity (%s, %s): got %v, want ErrNotFound", issuer, subject, err)
	}
}

func TestPGRekeyIdentityIssuers_Hit(t *testing.T) {
	pg := newTestPG(t)
	ctx := t.Context()
	jane := seedIdentity(t, pg, "jane", issOld, subJane)
	admin := auth.RoleAdmin
	if _, err := pg.UpdateUser(ctx, *jane.Id, api.UserPatch{Role: &admin}); err != nil {
		t.Fatalf("promote: %v", err)
	}

	got, err := pg.RekeyIdentityIssuers(ctx, issNew, []string{issOld})
	if err != nil {
		t.Fatalf("rekey: %v", err)
	}
	want := []RekeyedIdentity{{UserID: *jane.Id, Subject: subJane, FromIssuer: issOld}}
	if !slices.Equal(got, want) {
		t.Errorf("rekeyed = %+v, want %+v", got, want)
	}

	u := wantIdentityUser(t, pg, issNew, subJane, *jane.Id)
	if string(u.Role) != auth.RoleAdmin {
		t.Errorf("role = %q, want admin", u.Role)
	}
	wantNoIdentity(t, pg, issOld, subJane)

	var users int
	if err := pg.pool.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&users); err != nil {
		t.Fatalf("count users: %v", err)
	}
	if users != 1 {
		t.Errorf("users = %d, want 1", users)
	}
}

func TestPGRekeyIdentityIssuers_SecondRunIsNoOp(t *testing.T) {
	pg := newTestPG(t)
	ctx := t.Context()
	jane := seedIdentity(t, pg, "jane", issOld, subJane)

	if _, err := pg.RekeyIdentityIssuers(ctx, issNew, []string{issOld}); err != nil {
		t.Fatalf("first rekey: %v", err)
	}
	got, err := pg.RekeyIdentityIssuers(ctx, issNew, []string{issOld})
	if err != nil {
		t.Fatalf("second rekey: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Errorf("second rekey = %#v, want non-nil empty slice", got)
	}
	wantIdentityUser(t, pg, issNew, subJane, *jane.Id)
}

func TestPGRekeyIdentityIssuers_NoLegacyRows(t *testing.T) {
	pg := newTestPG(t)
	jane := seedIdentity(t, pg, "jane", issNew, subJane)

	got, err := pg.RekeyIdentityIssuers(t.Context(), issNew, []string{issOld})
	if err != nil {
		t.Fatalf("rekey: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("rekeyed = %+v, want none", got)
	}
	wantIdentityUser(t, pg, issNew, subJane, *jane.Id)
}

func TestPGRekeyIdentityIssuers_EmptyLegacyList(t *testing.T) {
	pg := newTestPG(t)
	jane := seedIdentity(t, pg, "jane", issOld, subJane)

	got, err := pg.RekeyIdentityIssuers(t.Context(), issNew, nil)
	if err != nil {
		t.Fatalf("rekey: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("rekeyed = %+v, want none", got)
	}
	wantIdentityUser(t, pg, issOld, subJane, *jane.Id)
}

func TestPGRekeyIdentityIssuers_SkipsSubjectAlreadyUnderCurrent(t *testing.T) {
	pg := newTestPG(t)
	jane := seedIdentity(t, pg, "jane", issOld, subJane)
	dup := seedIdentity(t, pg, "jane-dup", issNew, subJane)
	bob := seedIdentity(t, pg, "bob", issOld, "sub-bob")

	got, err := pg.RekeyIdentityIssuers(t.Context(), issNew, []string{issOld})
	if err != nil {
		t.Fatalf("rekey: %v", err)
	}
	want := []RekeyedIdentity{{UserID: *bob.Id, Subject: "sub-bob", FromIssuer: issOld}}
	if !slices.Equal(got, want) {
		t.Errorf("rekeyed = %+v, want %+v", got, want)
	}
	wantIdentityUser(t, pg, issNew, subJane, *dup.Id)
	wantIdentityUser(t, pg, issOld, subJane, *jane.Id)
	wantIdentityUser(t, pg, issNew, "sub-bob", *bob.Id)
}

func TestPGRekeyIdentityIssuers_DeclaredOrderWins(t *testing.T) {
	pg := newTestPG(t)
	a := seedIdentity(t, pg, "a", issOld, "sub-x")
	b := seedIdentity(t, pg, "b", issOld2, "sub-x")

	got, err := pg.RekeyIdentityIssuers(t.Context(), issNew, []string{issOld2, issOld})
	if err != nil {
		t.Fatalf("rekey: %v", err)
	}
	want := []RekeyedIdentity{{UserID: *b.Id, Subject: "sub-x", FromIssuer: issOld2}}
	if !slices.Equal(got, want) {
		t.Errorf("rekeyed = %+v, want %+v", got, want)
	}
	wantIdentityUser(t, pg, issNew, "sub-x", *b.Id)
	wantIdentityUser(t, pg, issOld, "sub-x", *a.Id)
}

func TestPGRekeyIdentityIssuers_DisabledUser(t *testing.T) {
	pg := newTestPG(t)
	ctx := t.Context()
	jane := seedIdentity(t, pg, "jane", issOld, subJane)
	disabled := true
	if _, err := pg.UpdateUser(ctx, *jane.Id, api.UserPatch{Disabled: &disabled}); err != nil {
		t.Fatalf("disable: %v", err)
	}

	got, err := pg.RekeyIdentityIssuers(ctx, issNew, []string{issOld})
	if err != nil {
		t.Fatalf("rekey: %v", err)
	}
	want := []RekeyedIdentity{{UserID: *jane.Id, Subject: subJane, FromIssuer: issOld}}
	if !slices.Equal(got, want) {
		t.Errorf("rekeyed = %+v, want %+v", got, want)
	}

	var issuer string
	if err := pg.pool.QueryRow(ctx,
		"SELECT issuer FROM user_identities WHERE user_id = $1", *jane.Id).Scan(&issuer); err != nil {
		t.Fatalf("select issuer: %v", err)
	}
	if issuer != issNew {
		t.Errorf("stored issuer = %q, want %q", issuer, issNew)
	}
	// Disabled semantics are unchanged: the identity resolves to no active user.
	wantNoIdentity(t, pg, issNew, subJane)
}

func TestPGRekeyIdentityIssuers_ExactMatchOnly(t *testing.T) {
	pg := newTestPG(t)
	jane := seedIdentity(t, pg, "jane", issOld, subJane)

	got, err := pg.RekeyIdentityIssuers(t.Context(), issNew, []string{issOld + "/"})
	if err != nil {
		t.Fatalf("rekey: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("rekeyed = %+v, want none", got)
	}
	wantIdentityUser(t, pg, issOld, subJane, *jane.Id)
}

func TestPGRekeyIdentityIssuers_RoundTrip(t *testing.T) {
	pg := newTestPG(t)
	ctx := t.Context()
	jane := seedIdentity(t, pg, "jane", issOld, subJane)

	if _, err := pg.RekeyIdentityIssuers(ctx, issNew, []string{issOld}); err != nil {
		t.Fatalf("forward rekey: %v", err)
	}
	got, err := pg.RekeyIdentityIssuers(ctx, issOld, []string{issNew})
	if err != nil {
		t.Fatalf("reverse rekey: %v", err)
	}
	want := []RekeyedIdentity{{UserID: *jane.Id, Subject: subJane, FromIssuer: issNew}}
	if !slices.Equal(got, want) {
		t.Errorf("rekeyed = %+v, want %+v", got, want)
	}
	wantIdentityUser(t, pg, issOld, subJane, *jane.Id)
	wantNoIdentity(t, pg, issNew, subJane)
}

func TestPGCountIdentitiesByIssuer(t *testing.T) {
	pg := newTestPG(t)
	ctx := t.Context()

	empty, err := pg.CountIdentitiesByIssuer(ctx)
	if err != nil {
		t.Fatalf("count on empty table: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("empty table counts = %+v, want none", empty)
	}

	seedIdentity(t, pg, "jane", issOld, subJane)
	seedIdentity(t, pg, "bob", issOld, "sub-bob")
	seedIdentity(t, pg, "carol", issNew, "sub-carol")

	got, err := pg.CountIdentitiesByIssuer(ctx)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	want := []IssuerCount{{Issuer: issNew, Count: 1}, {Issuer: issOld, Count: 2}}
	if !slices.Equal(got, want) {
		t.Errorf("counts = %+v, want %+v", got, want)
	}
}
