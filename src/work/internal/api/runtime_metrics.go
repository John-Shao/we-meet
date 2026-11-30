package api

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	workdb "github.com/we-meet/work/internal/db"
)

const unknownOperationAgesSQL = `
SELECT extract(epoch FROM (clock_timestamp() - event.created_at)) / 60.0
FROM work.operation operation
JOIN work.run run ON run.id = operation.run_id AND run.org_id = operation.org_id
LEFT JOIN LATERAL (
  SELECT task_event.created_at
  FROM work.task_event task_event
  WHERE task_event.org_id = operation.org_id
    AND task_event.task_id = run.task_id
    AND task_event.type = 'operation.unknown'
    AND task_event.payload ->> 'operation_id' = operation.id::text
  ORDER BY task_event.created_at DESC, task_event.seq DESC
  LIMIT 1
) event ON true
WHERE operation.org_id = current_setting('app.org_id', true)
  AND operation.state = 'unknown'
ORDER BY 1`

const unsettledReservationsSQL = `
SELECT count(*)::bigint
FROM work.quota_reservation reservation
WHERE reservation.org_id = current_setting('app.org_id', true)
  AND reservation.state IN ('held', 'unknown')
  AND reservation.created_at <= clock_timestamp() - interval '30 minutes'`

type runtimeOrgMetrics struct {
	unknownAges           []float64
	unsettledReservations int64
}

func (s *Server) collectRuntimeMetrics(ctx context.Context) error {
	if len(s.metricsOrgIDs) == 0 {
		return errors.New("metrics org roster is required")
	}
	snapshot := make(map[string]runtimeOrgMetrics, len(s.metricsOrgIDs))
	for _, orgID := range s.metricsOrgIDs {
		var reading runtimeOrgMetrics
		err := workdb.WithAPIOrgContext(ctx, s.pool, orgID, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, unknownOperationAgesSQL)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var age pgtype.Float8
				if err := rows.Scan(&age); err != nil {
					return err
				}
				if !age.Valid || age.Float64 < 0 {
					return errors.New("unknown operation has no valid operation.unknown event")
				}
				reading.unknownAges = append(reading.unknownAges, age.Float64)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			return tx.QueryRow(ctx, unsettledReservationsSQL).Scan(&reading.unsettledReservations)
		})
		if err != nil {
			return fmt.Errorf("collect runtime metrics for org %q: %w", orgID, err)
		}
		snapshot[orgID] = reading
	}
	s.metrics.applyRuntimeMetrics(snapshot)
	return nil
}

func (m *apiMetrics) applyRuntimeMetrics(snapshot map[string]runtimeOrgMetrics) {
	for orgID, reading := range snapshot {
		m.unknownOperations.WithLabelValues(orgID).Set(float64(len(reading.unknownAges)))
		observer := m.unknownOperationAge.WithLabelValues(orgID)
		maximum := float64(0)
		for _, age := range reading.unknownAges {
			if age > maximum {
				maximum = age
			}
			observer.Observe(age)
		}
		m.unknownOperationAgeMax.WithLabelValues(orgID).Set(maximum)
		m.unsettledReservations.WithLabelValues(orgID).Set(float64(reading.unsettledReservations))
	}
}
