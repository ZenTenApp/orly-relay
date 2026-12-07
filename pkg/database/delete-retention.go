//go:build !(js && wasm)

package database

import (
	"bytes"
	"context"
	"encoding/binary"
	"time"

	"github.com/dgraph-io/badger/v4"
	"git.smesh.lol/orly/pkg/lol/chk"
	"git.smesh.lol/orly/pkg/lol/log"
	"git.smesh.lol/orly/pkg/database/indexes"
	"git.smesh.lol/orly/pkg/database/indexes/types"
	"git.smesh.lol/orly/pkg/nostr/encoders/event"
)

// RetentionStats summarizes one DeleteOlderThan run.
type RetentionStats struct {
	Deleted   int
	Failed    int
	Remaining int // events still past their cutoff when the run stopped early
	Elapsed   time.Duration
}

const (
	retentionBatch      = 5000
	retentionBatchPause = time.Second
	// kc- key: 3 prefix | 2 kind | 8 created_at | 5 serial
	kindKeyLen = 18
)

// DeleteOlderThan deletes events whose created_at is older than the cutoff
// returned for their kind. cutoff returns a unix timestamp; 0 keeps the kind
// forever. It walks the kind/created_at index one kind at a time, seeking past
// retained ranges, so only index keys of deleted events are read. Batches run
// until no expired events remain, ctx is done, or deadline passes.
func (d *D) DeleteOlderThan(
	ctx context.Context, cutoff func(kind uint16) int64, deadline time.Time,
) (st RetentionStats) {
	t0 := time.Now()
	prf := new(bytes.Buffer)
	if _, err := indexes.KindPrefix.Write(prf); chk.E(err) {
		return
	}
	start := prf.Bytes()
	for start != nil {
		if ctx.Err() != nil || time.Now().After(deadline) {
			st.Remaining = d.countOlderThan(prf.Bytes(), start, cutoff)
			break
		}
		var sers types.Uint40s
		sers, start = d.collectOlderThan(prf.Bytes(), start, cutoff, retentionBatch)
		deleted := 0
		for i, ser := range sers {
			if d.deleteSerialSafe(ser) {
				deleted++
			} else {
				st.Failed++
			}
			if (i+1)%expiredCleanupRateLimit == 0 {
				time.Sleep(expiredCleanupDelay)
			}
		}
		if deleted > 0 {
			d.InvalidateQueryCache()
		}
		st.Deleted += deleted
		if start != nil {
			select {
			case <-ctx.Done():
			case <-time.After(retentionBatchPause):
			}
		}
	}
	st.Elapsed = time.Since(t0)
	return
}

// deleteSerialSafe deletes one event, recovering from Badger panics so a
// single bad delete cannot take down the relay.
func (d *D) deleteSerialSafe(ser *types.Uint40) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			log.E.F("retention: panic deleting serial %d: %v", ser.Get(), r)
			ok = false
		}
	}()
	var ev *event.E
	var err error
	if ev, err = d.FetchEventBySerial(ser); chk.E(err) || ev == nil {
		return false
	}
	return !chk.E(d.DeleteEventBySerial(context.Background(), ser, ev))
}

// collectOlderThan returns up to limit serials past their kind's cutoff,
// scanning from start, and the key to resume from (nil when the index is done).
func (d *D) collectOlderThan(
	prefix, start []byte, cutoff func(kind uint16) int64, limit int,
) (sers types.Uint40s, next []byte) {
	_ = d.walkOlderThan(prefix, start, cutoff, func(k []byte) bool {
		ser := new(types.Uint40)
		if chk.E(ser.UnmarshalRead(bytes.NewReader(k[13:kindKeyLen]))) {
			return true
		}
		sers = append(sers, ser)
		if len(sers) >= limit {
			next = append(append([]byte{}, k...), 0)
			return false
		}
		return true
	})
	return
}

func (d *D) countOlderThan(prefix, start []byte, cutoff func(kind uint16) int64) (n int) {
	_ = d.walkOlderThan(prefix, start, cutoff, func([]byte) bool { n++; return true })
	return
}

// walkOlderThan calls fn for each kc- key at or after start whose created_at is
// before its kind's cutoff. fn returns false to stop.
func (d *D) walkOlderThan(
	prefix, start []byte, cutoff func(kind uint16) int64, fn func(k []byte) bool,
) error {
	kindStart := func(kind uint32) []byte {
		k := append([]byte{}, prefix...)
		return binary.BigEndian.AppendUint16(k, uint16(kind))
	}
	return d.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.Prefix = prefix
		it := txn.NewIterator(opts)
		defer it.Close()
		it.Seek(start)
		for it.Valid() {
			k := it.Item().Key()
			if len(k) != kindKeyLen {
				it.Next()
				continue
			}
			kind := binary.BigEndian.Uint16(k[3:5])
			c := cutoff(kind)
			if c <= 0 || int64(binary.BigEndian.Uint64(k[5:13])) >= c {
				// Retained: everything after this key in the kind is newer.
				if kind == 0xFFFF {
					return nil
				}
				it.Seek(kindStart(uint32(kind) + 1))
				continue
			}
			if !fn(k) {
				return nil
			}
			it.Next()
		}
		return nil
	})
}
