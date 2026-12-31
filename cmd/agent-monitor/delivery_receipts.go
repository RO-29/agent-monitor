package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
)

type deliveryReceipt struct {
	ID        string `json:"id"`
	ThreadID  string `json:"threadId"`
	State     string `json:"state"`
	Mode      string `json:"mode"`
	UpdatedAt int64  `json:"updatedAt"`
	nativeID  string
}

type deliveryContextKey struct{}
type deliveryReservationKey struct{}

var commandIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func beginDelivery(t *orchTx, thread, id, action string, payload any) (deliveryReceipt, bool, error) {
	r := deliveryReceipt{ID: id, ThreadID: thread, Mode: action, State: "pending", UpdatedAt: t.now, nativeID: newUUID()}
	if !commandIDPattern.MatchString(id) {
		return r, false, orchBadRequest("invalid commandId")
	}
	b, err := json.Marshal([]any{thread, action, payload})
	if err != nil {
		return r, false, err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(b))
	var previous string
	err = t.tx.QueryRow(`SELECT digest,state,mode,updated_at,native_id FROM delivery_receipts WHERE id=?`, id).
		Scan(&previous, &r.State, &r.Mode, &r.UpdatedAt, &r.nativeID)
	if err == nil {
		if previous != digest {
			return r, false, orchConflict("commandId belongs to another request")
		}
		if r.State != "sent" && r.State != "queued" {
			return r, false, orchConflict("command is " + r.State + ". Check the thread and receipt before sending again")
		}
		return r, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return r, false, err
	}
	_, err = t.tx.Exec(`INSERT INTO delivery_receipts(id,thread_id,digest,state,mode,updated_at,native_id) VALUES(?,?,?,?,?,?,?)`,
		id, thread, digest, r.State, action, t.now, r.nativeID)
	return r, false, err
}

func setDelivery(t *orchTx, id, state, mode string) error {
	_, err := t.tx.Exec(`UPDATE delivery_receipts SET state=?,mode=?,updated_at=? WHERE id=?`, state, mode, t.now, id)
	return err
}

func deliveryState(err error) string {
	if err == nil {
		return "sent"
	}
	var he *orchHTTPError
	var se *orchSpendError
	if errors.Is(err, errOrchNotFound) || errors.As(err, &se) || (errors.As(err, &he) && he.code < 500) {
		return "failed"
	}
	return "unknown"
}

func deliveryUnknown() error {
	return &orchHTTPError{http.StatusBadGateway, "Delivery unknown. Check the thread and native queue before sending again."}
}

func (s *OrchStore) runDelivery(ctx context.Context, thread, id, action string, payload any, send func(context.Context) (string, error)) (deliveryReceipt, error) {
	if id == "" {
		id = newUUID()
	}
	var r deliveryReceipt
	var replay bool
	err := s.write(func(t *orchTx) error {
		var err error
		r, replay, err = beginDelivery(t, thread, id, action, payload)
		return err
	})
	if err != nil || replay {
		return r, err
	}
	ctx = context.WithValue(ctx, deliveryReservationKey{}, id)
	mode, sendErr := send(context.WithValue(ctx, deliveryContextKey{}, r.nativeID))
	r.Mode, r.State = firstOf(mode, action), deliveryState(sendErr)
	if (mode == "queued" || mode == "codex-wake-pending") && sendErr == nil {
		r.State = "queued"
	}
	// A queue worker or native event can finish before the submit call returns.
	finish := func(t *orchTx) error {
		r.UpdatedAt = t.now
		res, err := t.tx.Exec(`UPDATE delivery_receipts SET state=?,mode=?,updated_at=?
			WHERE id=? AND state='pending' AND mode=?`, r.State, r.Mode, t.now, id, action)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return t.tx.QueryRow(`SELECT state,mode,updated_at FROM delivery_receipts WHERE id=?`, id).
				Scan(&r.State, &r.Mode, &r.UpdatedAt)
		}
		t.emit(thread, "delivery.updated", r)
		return nil
	}
	// Retry only the receipt transaction. Never repeat the external send.
	if err := s.write(finish); err != nil && s.write(finish) != nil {
		r.State = "unknown"
		return r, deliveryUnknown()
	}
	return r, sendErr
}

func readReceipts(tx *sql.Tx, thread string) ([]deliveryReceipt, error) {
	return readSessionReceipts(tx, thread, "")
}

func readSessionReceipts(tx *sql.Tx, thread, session string) ([]deliveryReceipt, error) {
	rows, err := tx.Query(`SELECT id,thread_id,state,mode,updated_at FROM delivery_receipts WHERE thread_id IN (?,?) ORDER BY updated_at DESC,rowid DESC LIMIT 50`, thread, firstOf(session, thread))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []deliveryReceipt{}
	for rows.Next() {
		r := deliveryReceipt{ThreadID: thread}
		if err := rows.Scan(&r.ID, &r.ThreadID, &r.State, &r.Mode, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func watchedDelivery(r *http.Request, thread, id, action string, payload any, send func() (string, error)) (deliveryReceipt, error) {
	if orchMgr == nil || orchMgr.store == nil {
		if id != "" {
			return deliveryReceipt{}, &orchHTTPError{http.StatusServiceUnavailable, "Delivery receipts unavailable"}
		}
		mode, err := send()
		return deliveryReceipt{Mode: mode, ThreadID: thread, State: deliveryState(err)}, err
	}
	return orchMgr.store.runDelivery(r.Context(), thread, id, action, payload, func(context.Context) (string, error) {
		return send()
	})
}

func (s *OrchStore) finishNative(thread, client, submission, state string) error {
	if client == "" && submission == "" {
		return nil
	}
	return s.write(func(t *orchTx) error {
		if submission != "" {
			err := t.tx.QueryRow(`SELECT client_id FROM native_submissions WHERE thread_id=? AND submission_id=?`, thread, submission).Scan(&client)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
		}
		r := deliveryReceipt{ThreadID: thread, State: state, Mode: "native-queue", UpdatedAt: t.now}
		err := t.tx.QueryRow(`SELECT id FROM delivery_receipts WHERE thread_id=? AND native_id=? AND state IN ('pending','queued','unknown')`, thread, client).Scan(&r.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := setDelivery(t, r.ID, state, r.Mode); err != nil {
			return err
		}
		if _, err := t.tx.Exec(`DELETE FROM native_submissions WHERE thread_id=? AND client_id=?`, thread, client); err != nil {
			return err
		}
		t.emit(thread, "delivery.updated", r)
		return nil
	})
}
