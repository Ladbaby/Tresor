package store

import (
	"database/sql"
	"encoding/json"
)

// ManagedInferenceSnapshot retrieves immutable admission provenance without bodies.
func (s *Store) ManagedInferenceSnapshot(execution string, epoch int64, inference string) (json.RawMessage, error) {
	var snapshot string
	err := s.db.QueryRow(`SELECT snapshot_json FROM managed_inferences WHERE execution_id=? AND epoch=? AND inference_id=?`, execution, epoch, inference).Scan(&snapshot)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(snapshot), nil
}

// ManagedSegmentPending reports whether a visible call still lacks a bound outcome.
func (s *Store) ManagedSegmentPending(seg ManagedSegment) (bool, error) {
	for _, id := range seg.PendingClientIDs {
		var n int
		if err := s.db.QueryRow(`SELECT count(*) FROM managed_client_results WHERE execution_id=? AND epoch=? AND call_id=?`, seg.ExecutionID, seg.Epoch, id).Scan(&n); err != nil {
			return false, err
		}
		if n == 0 {
			return true, nil
		}
	}
	return false, nil
}

// ManagedInferenceState is used to distinguish uncertain checkpoints from settled history.
func (s *Store) ManagedInferenceState(execution string, epoch int64, inference string) (string, error) {
	var status string
	err := s.db.QueryRow(`SELECT status FROM managed_inferences WHERE execution_id=? AND epoch=? AND inference_id=?`, execution, epoch, inference).Scan(&status)
	if err == sql.ErrNoRows {
		return "", ErrIntegrationNotFound
	}
	return status, err
}

// AbandonManagedInferences settles inferences that were running when the
// process last stopped.
//
// A turn abandoned mid-loop -- the client hung up while the downstream was
// still working, so context cancellation unwound the loop before it finalized
// -- leaves its row 'running' forever. Nothing can finish it: the execution id
// is derived per request, so no later request will ever claim the same row.
// Treating them as 'abandoned' rather than 'complete' keeps them unexploitable
// as replay authorities: every reader asks for 'complete' explicitly, and a
// checkpointed turn still recovers from its segments exactly as before.
//
// It is called once at startup, where no inference can legitimately be running.
func (s *Store) AbandonManagedInferences() (int64, error) {
	res, err := s.db.Exec(`UPDATE managed_inferences SET status='abandoned' WHERE status='running'`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
