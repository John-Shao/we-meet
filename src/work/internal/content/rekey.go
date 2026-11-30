package content

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	workdb "github.com/we-meet/work/internal/db"
)

type RekeyClaim struct {
	ObjectID         string
	RegistryID       string
	ContentRef       string
	LeaseID          string
	Fence            int64
	KeyVersion       int
	TargetKeyVersion int
}

func ClaimRekeys(ctx context.Context, pool *pgxpool.Pool, orgID, owner string, limit, leaseSeconds, targetVersion int) ([]RekeyClaim, error) {
	claims := []RekeyClaim{}
	err := workdb.WithWorkerOrgContext(ctx, pool, orgID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT * FROM work.claim_content_rekey($1, $2, $3, $4, $5)`,
			orgID, owner, limit, leaseSeconds, targetVersion)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var claim RekeyClaim
			if err := rows.Scan(&claim.ObjectID, &claim.RegistryID, &claim.ContentRef,
				&claim.LeaseID, &claim.Fence, &claim.KeyVersion, &claim.TargetKeyVersion); err != nil {
				return err
			}
			claims = append(claims, claim)
		}
		return rows.Err()
	})
	return claims, err
}

func RenewRekeyLease(ctx context.Context, pool *pgxpool.Pool, orgID, registryID, leaseID string, fence int64, leaseSeconds int) (bool, error) {
	var renewed bool
	err := workdb.WithWorkerOrgContext(ctx, pool, orgID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT work.renew_content_rekey_lease($1, $2, $3, $4, $5)`,
			orgID, registryID, leaseID, fence, leaseSeconds).Scan(&renewed)
	})
	return renewed, err
}

func CompleteRekey(ctx context.Context, pool *pgxpool.Pool, orgID, registryID, leaseID string, fence int64, targetVersion int) (string, error) {
	var outcome string
	err := workdb.WithWorkerOrgContext(ctx, pool, orgID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT work.complete_content_rekey($1, $2, $3, $4, $5)`,
			orgID, registryID, leaseID, fence, targetVersion).Scan(&outcome)
	})
	return outcome, err
}

func RekeyInProgress(ctx context.Context, pool *pgxpool.Pool, orgID, contentRef string) (bool, error) {
	var inProgress bool
	err := workdb.WithWorkerOrgContext(ctx, pool, orgID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT work.content_object_rekey_in_progress($1, $2)`,
			orgID, contentRef).Scan(&inProgress)
	})
	return inProgress, err
}

func RetryRekeys(ctx context.Context, pool *pgxpool.Pool, orgID, owner string, limit int) (int, error) {
	var retried int
	err := workdb.WithWorkerOrgContext(ctx, pool, orgID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT work.retry_content_rekeys($1, $2, $3)`,
			orgID, owner, limit).Scan(&retried)
	})
	return retried, err
}
