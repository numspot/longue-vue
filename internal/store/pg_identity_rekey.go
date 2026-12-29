package store

// Re-keying of OIDC identities after an issuer change (ADR-0046).

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// RekeyedIdentity is one user_identities row moved to the current issuer.
type RekeyedIdentity struct {
	UserID     uuid.UUID
	Subject    string
	FromIssuer string
}

// IssuerCount is the number of identities stored under one issuer.
type IssuerCount struct {
	Issuer string
	Count  int
}

// RekeyIdentityIssuers moves every identity stored under one of the legacy
// issuers to the current issuer and returns the rows it moved. Matching is
// on the subject only and issuer strings are compared exactly.
//
// An identity whose subject already exists under the current issuer is left
// alone. Legacy issuers are processed in the given order, so when two of
// them hold the same subject the first one wins. The whole list runs in one
// transaction; calling it again moves nothing.
func (p *PG) RekeyIdentityIssuers(ctx context.Context, current string, legacy []string) ([]RekeyedIdentity, error) {
	out := []RekeyedIdentity{}
	if err := p.withTx(ctx, "rekey identity issuers", func(tx pgx.Tx) error {
		for _, from := range legacy {
			if from == current {
				continue
			}
			moved, err := rekeyIdentityIssuer(ctx, tx, current, from)
			if err != nil {
				return fmt.Errorf("rekey identities from %q: %w", from, err)
			}
			out = append(out, moved...)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// rekeyIdentityIssuer moves the identities of a single legacy issuer. One
// statement per issuer lets a later issuer see the rows an earlier one moved.
func rekeyIdentityIssuer(ctx context.Context, tx pgx.Tx, current, from string) ([]RekeyedIdentity, error) {
	rows, err := tx.Query(ctx,
		`UPDATE user_identities ui
		    SET issuer = $1
		  WHERE ui.issuer = $2
		    AND NOT EXISTS (SELECT 1 FROM user_identities c
		                     WHERE c.issuer = $1 AND c.subject = ui.subject)
		 RETURNING ui.user_id, ui.subject`,
		current, from,
	)
	if err != nil {
		return nil, fmt.Errorf("update: %w", err)
	}
	defer rows.Close()

	var moved []RekeyedIdentity
	for rows.Next() {
		r := RekeyedIdentity{FromIssuer: from}
		if err := rows.Scan(&r.UserID, &r.Subject); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		moved = append(moved, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows: %w", err)
	}
	return moved, nil
}

// CountIdentitiesByIssuer returns the number of identities stored under each
// issuer, ordered by issuer.
func (p *PG) CountIdentitiesByIssuer(ctx context.Context) ([]IssuerCount, error) {
	rows, err := p.pool.Query(ctx,
		`SELECT issuer, count(*) FROM user_identities GROUP BY issuer ORDER BY issuer`)
	if err != nil {
		return nil, fmt.Errorf("count identities by issuer: %w", err)
	}
	defer rows.Close()

	out := []IssuerCount{}
	for rows.Next() {
		var c IssuerCount
		if err := rows.Scan(&c.Issuer, &c.Count); err != nil {
			return nil, fmt.Errorf("scan issuer count: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("issuer count rows: %w", err)
	}
	return out, nil
}
