package governance

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	workdb "github.com/we-meet/work/internal/db"
	"github.com/we-meet/work/internal/host"
)

// HostBinding is the operator-managed translation from a Work org to a Host org.
// Revision is a pointer so malformed NULL revisions fail closed at read time.
type HostBinding struct {
	WorkOrgID  string     `json:"work_org_id"`
	HostOrgID  *uuid.UUID `json:"host_org_id"`
	Scope      string     `json:"governance_scope"`
	Provenance string     `json:"provenance"`
	Revision   *int64     `json:"revision"`
}

type Store interface {
	LoadHostBindings(ctx context.Context) ([]HostBinding, error)
	Cursor(ctx context.Context, orgID string) (int64, bool, error)
	RecordGap(ctx context.Context, orgID string, expectedBindingRevision int64, gap *host.GovernanceGap, hostFetchSeq int64) (Result, error)
	Consume(
		ctx context.Context,
		orgID string,
		expectedBindingRevision int64,
		events []host.GovernanceEvent,
		gap *host.GovernanceGap,
		initializeFrom *int64,
	) (Result, error)
}

type Result struct {
	Consumed       int64
	Released       int64
	LastEventSeq   int64
	GapReportID    *string
	FromSeq        *int64
	ToSeqExclusive *int64
}

type PGStore struct {
	Pool *pgxpool.Pool
}

// LoadHostBindings reads all bindings in one repeatable-read transaction. The
// security-definer function is intentionally called with no app.org_id context.
func (s *PGStore) LoadHostBindings(ctx context.Context) ([]HostBinding, error) {
	if s == nil || s.Pool == nil {
		return nil, &StoreError{Code: "store_unconfigured", Message: "governance store pool is required"}
	}
	var bindings []HostBinding
	err := workdb.WithGovernanceSnapshotContext(ctx, s.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT work_org_id, host_org_id, governance_scope, provenance, revision
			FROM work.governance_host_bindings()
			ORDER BY work_org_id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var binding HostBinding
			var hostOrgID sql.NullString
			if err := rows.Scan(&binding.WorkOrgID, &hostOrgID, &binding.Scope, &binding.Provenance, &binding.Revision); err != nil {
				return err
			}
			if hostOrgID.Valid {
				parsed, err := uuid.Parse(hostOrgID.String)
				if err != nil {
					return fmt.Errorf("invalid host_org_id for %q: %w", binding.WorkOrgID, err)
				}
				binding.HostOrgID = &parsed
			}
			bindings = append(bindings, binding)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if bindings == nil {
			bindings = []HostBinding{}
		}
		return nil
	})
	if err != nil {
		return nil, &StoreError{Code: "governance_binding_snapshot_failed", Message: err.Error(), Err: err}
	}
	return bindings, nil
}

func (s *PGStore) Cursor(ctx context.Context, orgID string) (int64, bool, error) {
	if s == nil || s.Pool == nil {
		return 0, false, &StoreError{Code: "store_unconfigured", Message: "governance store pool is required"}
	}
	var cursor sql.NullInt64
	err := workdb.WithGovernanceContext(ctx, s.Pool, orgID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT work.governance_event_cursor_current($1)`, orgID).Scan(&cursor)
	})
	if err != nil {
		return 0, false, &StoreError{Code: "governance_cursor_read_failed", Message: err.Error(), Err: err}
	}
	if !cursor.Valid {
		return 0, false, nil
	}
	return cursor.Int64, true, nil
}

func (s *PGStore) RecordGap(ctx context.Context, orgID string, expectedBindingRevision int64, gap *host.GovernanceGap, hostFetchSeq int64) (Result, error) {
	if s == nil || s.Pool == nil {
		return Result{}, &StoreError{Code: "store_unconfigured", Message: "governance store pool is required"}
	}
	if gap == nil {
		return Result{}, &StoreError{Code: "governance_gap_invalid", Message: "gap attestation is required"}
	}
	gapJSON, err := json.Marshal(gap)
	if err != nil {
		return Result{}, &StoreError{Code: "governance_encode_failed", Message: err.Error(), Err: err}
	}
	var result Result
	err = workdb.WithGovernanceContext(ctx, s.Pool, orgID, func(tx pgx.Tx) error {
		if err := lockGovernanceHostBinding(ctx, tx, orgID, expectedBindingRevision); err != nil {
			return err
		}
		var payload []byte
		if err := tx.QueryRow(ctx,
			`SELECT work.record_governance_gap($1, $2::jsonb, $3::bigint)`,
			orgID, gapJSON, hostFetchSeq,
		).Scan(&payload); err != nil {
			return err
		}
		var wire struct {
			GapReportID    *string `json:"gap_report_id"`
			FromSeq        *int64  `json:"from_seq"`
			ToSeqExclusive *int64  `json:"to_seq_exclusive"`
		}
		if err := json.Unmarshal(payload, &wire); err != nil {
			return &StoreError{Code: "governance_result_invalid", Message: err.Error(), Err: err}
		}
		if wire.GapReportID == nil || wire.FromSeq == nil || wire.ToSeqExclusive == nil {
			return &StoreError{Code: "governance_result_invalid", Message: "gap result is missing required fields"}
		}
		result = Result{GapReportID: wire.GapReportID, FromSeq: wire.FromSeq, ToSeqExclusive: wire.ToSeqExclusive}
		return nil
	})
	if err != nil {
		var storeErr *StoreError
		if errors.As(err, &storeErr) {
			return Result{}, storeErr
		}
		return Result{}, &StoreError{Code: "governance_gap_record_failed", Message: err.Error(), Err: err}
	}
	return result, nil
}

func (s *PGStore) Consume(
	ctx context.Context,
	orgID string,
	expectedBindingRevision int64,
	events []host.GovernanceEvent,
	gap *host.GovernanceGap,
	initializeFrom *int64,
) (Result, error) {
	if s == nil || s.Pool == nil {
		return Result{}, &StoreError{Code: "store_unconfigured", Message: "governance store pool is required"}
	}
	if events == nil {
		events = []host.GovernanceEvent{}
	}
	eventJSON, err := json.Marshal(events)
	if err != nil {
		return Result{}, &StoreError{Code: "governance_encode_failed", Message: err.Error(), Err: err}
	}
	var gapJSON []byte
	if gap != nil {
		gapJSON, err = json.Marshal(gap)
		if err != nil {
			return Result{}, &StoreError{Code: "governance_encode_failed", Message: err.Error(), Err: err}
		}
	}
	var initialize any
	if initializeFrom != nil {
		initialize = *initializeFrom
	}
	var result Result
	err = workdb.WithGovernanceContext(ctx, s.Pool, orgID, func(tx pgx.Tx) error {
		if err := lockGovernanceHostBinding(ctx, tx, orgID, expectedBindingRevision); err != nil {
			return err
		}
		var payload []byte
		if err := tx.QueryRow(ctx,
			`SELECT work.consume_governance_events($1, $2::jsonb, $3::jsonb, $4::bigint)`,
			orgID, eventJSON, gapJSON, initialize,
		).Scan(&payload); err != nil {
			return err
		}
		var wire struct {
			Consumed       *int64  `json:"consumed"`
			Released       *int64  `json:"released"`
			LastEventSeq   *int64  `json:"last_event_seq"`
			GapReportID    *string `json:"gap_report_id"`
			FromSeq        *int64  `json:"from_seq"`
			ToSeqExclusive *int64  `json:"to_seq_exclusive"`
		}
		if err := json.Unmarshal(payload, &wire); err != nil {
			return &StoreError{Code: "governance_result_invalid", Message: err.Error(), Err: err}
		}
		if wire.Consumed == nil || wire.Released == nil || wire.LastEventSeq == nil {
			return &StoreError{Code: "governance_result_invalid", Message: "consume result is missing required fields"}
		}
		result = Result{
			Consumed:       *wire.Consumed,
			Released:       *wire.Released,
			LastEventSeq:   *wire.LastEventSeq,
			GapReportID:    wire.GapReportID,
			FromSeq:        wire.FromSeq,
			ToSeqExclusive: wire.ToSeqExclusive,
		}
		return nil
	})
	if err != nil {
		var storeErr *StoreError
		if errors.As(err, &storeErr) {
			return Result{}, storeErr
		}
		return Result{}, &StoreError{Code: "governance_consume_failed", Message: err.Error(), Err: err}
	}
	return result, nil
}

func lockGovernanceHostBinding(ctx context.Context, tx pgx.Tx, orgID string, expectedRevision int64) error {
	var current int64
	if err := tx.QueryRow(ctx,
		`SELECT work.lock_governance_host_binding($1, $2)`, orgID, expectedRevision).Scan(&current); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Message == "governance_revision_conflict" {
			return &StoreError{Code: "governance_binding_revision_conflict", Message: err.Error(), Err: err}
		}
		return err
	}
	return nil
}

type StoreError struct {
	Code    string
	Message string
	Err     error
}

func (e *StoreError) Error() string {
	if e.Err != nil {
		return e.Code + ": " + e.Message + ": " + e.Err.Error()
	}
	return e.Code + ": " + e.Message
}

func (e *StoreError) Unwrap() error { return e.Err }
