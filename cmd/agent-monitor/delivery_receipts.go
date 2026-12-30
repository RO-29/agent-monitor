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
	mode, sendErr := send(context.WithValue(ctx, deliveryContextKey{}, r.nativeID))
	r.Mode, r.State = firstOf(mode, action), deliveryState(sendErr)
	if mode == "queued" && sendErr == nil {
		r.State = "queued"
	}
	err = s.write(func(t *orchTx) error {
		r.UpdatedAt = t.now
		if err := setDelivery(t, id, r.State, r.Mode); err != nil {
			return err
		}
		t.emit(thread, "delivery.updated", r)
		return nil
	})
	if err != nil {
		r.State = "unknown"
		_ = s.write(func(t *orchTx) error { return setDelivery(t, id, r.State, r.Mode) })
		return r, deliveryUnknown()
	}
	return r, sendErr
}

func readReceipts(tx *sql.Tx, thread string) ([]deliveryReceipt, error) {
	rows, err := tx.Query(`SELECT id,state,mode,updated_at FROM delivery_receipts WHERE thread_id=? ORDER BY updated_at DESC,rowid DESC LIMIT 50`, thread)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []deliveryReceipt{}
	for rows.Next() {
		r := deliveryReceipt{ThreadID: thread}
		if err := rows.Scan(&r.ID, &r.State, &r.Mode, &r.UpdatedAt); err != nil {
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
