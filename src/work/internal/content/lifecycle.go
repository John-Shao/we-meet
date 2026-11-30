package content

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	workdb "github.com/we-meet/work/internal/db"
)

type ShredClaim struct {
	ObjectID   string
	RegistryID string
	ContentRef string
	LeaseID    string
	Fence      int64
	ExpiresAt  *time.Time
	KeyVersion int
}

func ClaimShreds(ctx context.Context, pool *pgxpool.Pool, orgID, owner string, limit, leaseSeconds int) ([]ShredClaim, error) {
	claims := []ShredClaim{}
	err := workdb.WithWorkerOrgContext(ctx, pool, orgID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT * FROM work.claim_content_shred($1, $2, $3, $4)`,
			orgID, owner, limit, leaseSeconds)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var claim ShredClaim
			var expiresAt *time.Time
			if err := rows.Scan(&claim.ObjectID, &claim.RegistryID, &claim.ContentRef,
				&claim.LeaseID, &claim.Fence, &expiresAt, &claim.KeyVersion); err != nil {
				return err
			}
			claim.ExpiresAt = expiresAt
			claims = append(claims, claim)
		}
		return rows.Err()
	})
	return claims, err
}

func RenewShredLease(ctx context.Context, pool *pgxpool.Pool, orgID, registryID, leaseID string, fence int64, leaseSeconds int) (bool, error) {
	var renewed bool
	err := workdb.WithWorkerOrgContext(ctx, pool, orgID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT work.renew_content_shred_lease($1, $2, $3, $4, $5)`,
			orgID, registryID, leaseID, fence, leaseSeconds).Scan(&renewed)
	})
	return renewed, err
}

func CompleteShred(ctx context.Context, pool *pgxpool.Pool, orgID, registryID, leaseID string, fence int64) (string, error) {
	var outcome string
	err := workdb.WithWorkerOrgContext(ctx, pool, orgID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT work.complete_content_shred($1, $2, $3, $4)`,
			orgID, registryID, leaseID, fence).Scan(&outcome)
	})
	return outcome, err
}
