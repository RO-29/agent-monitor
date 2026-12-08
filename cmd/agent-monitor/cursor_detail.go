package main

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// cursorOpenChat opens a Cursor chat store.db read-only in process (no sqlite3 child process).
func cursorOpenChat(storeDB string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+storeDB+"?mode=ro&_pragma=busy_timeout(3000)")
}

// cursorMetaJSON returns the chat's meta row: hex text that holds JSON.
func cursorMetaJSON(storeDB string) []byte {
	db, err := cursorOpenChat(storeDB)
	if err != nil {
		return nil
	}
	defer db.Close()
	var v string
	if db.QueryRow(`SELECT value FROM meta WHERE key='0' LIMIT 1`).Scan(&v) != nil {
		return nil
	}
	raw, err := hex.DecodeString(strings.TrimSpace(v))
	if err != nil {
		return nil
	}
	return raw
}

// cursorReadMetaFields parses the meta-row JSON: returns latestRootBlobId,
// name, mode, createdAt. Returns empty values on failure.
func cursorReadMetaFields(storeDB string) (rootHex, name, mode string, createdAt int64) {
	raw := cursorMetaJSON(storeDB)
	if raw == nil {
		return
	}
	var m struct {
		LatestRootBlobId string `json:"latestRootBlobId"`
		Name             string `json:"name"`
		Mode             string `json:"mode"`
		CreatedAt        int64  `json:"createdAt"`
	}
	if err := json.Unmarshal(raw, &m); err == nil {
		return m.LatestRootBlobId, m.Name, m.Mode, m.CreatedAt
	}
	return
}

// cursorLoadAllBlobs returns a map of blob-id (hex string) -> raw bytes.
func cursorLoadAllBlobs(storeDB string) map[string][]byte {
	db, err := cursorOpenChat(storeDB)
	if err != nil {
		return nil
	}
	defer db.Close()
	rows, err := db.Query(`SELECT id, data FROM blobs`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	res := map[string][]byte{}
	for rows.Next() {
		var id string
		var data []byte
		if rows.Scan(&id, &data) == nil {
			res[id] = data
		}
	}
	return res
}
