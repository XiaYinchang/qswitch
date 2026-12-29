package state

import (
	"database/sql"
	"errors"
)

// QuotaObservation is an actual probe result. Unlike the account's display
// snapshot, its class is not preserved after an unsuccessful request.
type QuotaObservation struct {
	Class   string
	Source  string
	Ts      int64
	UsedPct float64
}

func (d *DB) LatestQuota(tool, id string) (QuotaObservation, error) {
	var p QuotaObservation
	err := d.sql.QueryRow(`SELECT ts, IFNULL(class,''), IFNULL(source,''), IFNULL(used_pct,0) FROM quota_log WHERE tool=? AND stable_id=? ORDER BY ts DESC,rowid DESC LIMIT 1`, tool, id).
		Scan(&p.Ts, &p.Class, &p.Source, &p.UsedPct)
	return p, err
}

// LatestConfirmedQuota identifies when retained usage was last confirmed;
// a failed request must not make that record appear newer.
func (d *DB) LatestConfirmedQuota(tool, id string) (QuotaObservation, error) {
	var p QuotaObservation
	err := d.sql.QueryRow(`SELECT ts, IFNULL(class,''), IFNULL(source,''), IFNULL(used_pct,0) FROM quota_log WHERE tool=? AND stable_id=? AND class IN ('ok','soft','exhausted') ORDER BY ts DESC,rowid DESC LIMIT 1`, tool, id).
		Scan(&p.Ts, &p.Class, &p.Source, &p.UsedPct)
	return p, err
}

// QuotaClassSince tells when an account came to be in class: its first
// observation after the last one that found something else. A request that
// failed in between says nothing either way and does not start the count
// again. It is 0 when the log holds no such observation.
func (d *DB) QuotaClassSince(tool, id, class string) (int64, error) {
	var otherTs, otherRow int64
	err := d.sql.QueryRow(`SELECT ts, rowid FROM quota_log WHERE tool=? AND stable_id=? AND class NOT IN (?,'unknown') ORDER BY ts DESC,rowid DESC LIMIT 1`, tool, id, class).
		Scan(&otherTs, &otherRow)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	var since int64
	err = d.sql.QueryRow(`SELECT ts FROM quota_log WHERE tool=? AND stable_id=? AND class=? AND (ts>? OR ts=? AND rowid>?) ORDER BY ts,rowid LIMIT 1`, tool, id, class, otherTs, otherTs, otherRow).
		Scan(&since)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return since, err
}

// EachConfirmedQuota reads the whole log, account by account, oldest first. fn
// must not use the database: it has a single connection.
func (d *DB) EachConfirmedQuota(fn func(tool, id string, p QuotaObservation)) error {
	rows, err := d.sql.Query(`SELECT tool, stable_id, ts, class, IFNULL(source,''), IFNULL(used_pct,0) FROM quota_log WHERE class IN ('ok','soft','exhausted') ORDER BY tool, stable_id, ts, rowid`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var tool, id string
		var p QuotaObservation
		if err := rows.Scan(&tool, &id, &p.Ts, &p.Class, &p.Source, &p.UsedPct); err != nil {
			return err
		}
		fn(tool, id, p)
	}
	return rows.Err()
}
