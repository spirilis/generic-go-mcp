package mcp

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/spirilis/generic-go-mcp/logging"
	bolt "go.etcd.io/bbolt"
)

var (
	boltTasksBucket  = []byte("tasks")
	boltNoncesBucket = []byte("nonces")
	boltMetaBucket   = []byte("meta")
	boltSigningKey   = []byte("requestStateKey")
)

// boltTaskStore is TaskConfig.StorePath: a bbolt file of the library's own. It holds finished
// tasks until they expire (results included), tasks waiting for input (with the hook, state,
// arguments and answers they resume with), a marker for each running task (no arguments), the
// nonces of continuations already used, and the requestState signing key when the application
// configures none. The file is mode 0600.
type boltTaskStore struct {
	db *bolt.DB
	// nonceSweep is when consume last dropped expired nonces (unix seconds).
	nonceSweep atomic.Int64
}

func openBoltTaskStore(path string) (*boltTaskStore, error) {
	if _, err := os.Stat(path); err == nil {
		compactTaskStore(path)
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{boltTasksBucket, boltNoncesBucket, boltMetaBucket} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return &boltTaskStore{db: db}, nil
}

// compactTaskStore sweeps expired records and rewrites the file with only its live data,
// before the store is opened for use: bbolt reuses freed pages but never shrinks its file, so
// a burst of tasks would otherwise hold its peak size on the volume for good. While the
// process runs, freed pages are reused, so compacting at each start is enough. Any failure
// leaves the file as it was (logged): the store works uncompacted.
func compactTaskStore(path string) {
	src, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		logging.Warn("task store not compacted: open failed", "path", path, "error", err)
		return
	}
	if err := (&boltTaskStore{db: src}).sweep(time.Now()); err != nil {
		logging.Warn("task store not swept before compaction", "path", path, "error", err)
	}
	tmp := path + ".compact"
	_ = os.Remove(tmp) // left by a run that crashed; never the live store
	dst, err := bolt.Open(tmp, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		_ = src.Close()
		logging.Warn("task store not compacted: cannot create the copy", "path", tmp, "error", err)
		return
	}
	err = bolt.Compact(dst, src, 16<<20)
	_ = src.Close()
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		logging.Warn("task store not compacted", "path", path, "error", err)
	}
}

func (b *boltTaskStore) get(id string) (*taskRecord, bool, error) {
	var rec *taskRecord
	err := b.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(boltTasksBucket).Get([]byte(id))
		if raw == nil {
			return nil
		}
		rec = &taskRecord{}
		return json.Unmarshal(raw, rec)
	})
	if err != nil || rec == nil {
		return nil, false, err
	}
	return rec, true, nil
}

func (b *boltTaskStore) put(rec *taskRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return b.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(boltTasksBucket).Put([]byte(rec.ID), raw)
	})
}

// sweep scans the whole store for expired records and nonces. It runs once, at open, before
// compaction; while the process runs, the manager names the records to delete (deleteAll)
// and consume drops old nonces, so nothing has to decode every stored result to find them.
func (b *boltTaskStore) sweep(now time.Time) error {
	return b.db.Update(func(tx *bolt.Tx) error {
		// The buckets are missing only in a file this store never initialised (compaction runs
		// before the open that creates them): nothing to sweep.
		tasks, nonces := tx.Bucket(boltTasksBucket), tx.Bucket(boltNoncesBucket)
		if tasks == nil || nonces == nil {
			return nil
		}
		var dead [][]byte
		c := tasks.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var rec taskRecord
			if json.Unmarshal(v, &rec) != nil || (rec.terminal() && now.After(rec.ExpiresAt)) {
				dead = append(dead, append([]byte(nil), k...))
			}
		}
		for _, k := range dead {
			if err := tasks.Delete(k); err != nil {
				return err
			}
		}
		return sweepNonces(nonces, now)
	})
}

func sweepNonces(nonces *bolt.Bucket, now time.Time) error {
	var dead [][]byte
	c := nonces.Cursor()
	for k, v := c.First(); k != nil; k, v = c.Next() {
		if len(v) != 8 || now.Unix() > int64(binary.BigEndian.Uint64(v)) {
			dead = append(dead, append([]byte(nil), k...))
		}
	}
	for _, k := range dead {
		if err := nonces.Delete(k); err != nil {
			return err
		}
	}
	return nil
}

func (b *boltTaskStore) unfinished() ([]*taskRecord, error) {
	var out []*taskRecord
	err := b.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(boltTasksBucket).ForEach(func(k, v []byte) error {
			rec := &taskRecord{}
			if err := json.Unmarshal(v, rec); err != nil {
				return nil // unreadable: swept later
			}
			if !rec.terminal() {
				out = append(out, rec)
			}
			return nil
		})
	})
	return out, err
}

func (b *boltTaskStore) finishedRefs() (map[string]finishedRef, error) {
	out := map[string]finishedRef{}
	err := b.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(boltTasksBucket).ForEach(func(k, v []byte) error {
			var rec taskRecord
			if json.Unmarshal(v, &rec) != nil || !rec.terminal() {
				return nil
			}
			ref := finishedRef{at: rec.UpdatedAt, expires: rec.ExpiresAt, size: len(rec.Result) + finishedRecordOverhead}
			if rec.Error != nil {
				ref.size += len(rec.Error.Message)
			}
			out[string(k)] = ref
			return nil
		})
	})
	return out, err
}

func (b *boltTaskStore) deleteAll(ids []string) error {
	return b.db.Update(func(tx *bolt.Tx) error {
		bk := tx.Bucket(boltTasksBucket)
		for _, id := range ids {
			if err := bk.Delete([]byte(id)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (b *boltTaskStore) consume(nonce string, expiry time.Time) (bool, error) {
	fresh := false
	now := time.Now()
	// Drop expired nonces here, at most once a minute, as the memory store does: MRTR hooks
	// are used without Tasks too, so nothing else is sure to come by.
	last := b.nonceSweep.Load()
	sweep := now.Unix()-last >= 60 && b.nonceSweep.CompareAndSwap(last, now.Unix())
	err := b.db.Update(func(tx *bolt.Tx) error {
		bk := tx.Bucket(boltNoncesBucket)
		if sweep {
			if err := sweepNonces(bk, now); err != nil {
				return err
			}
		}
		if bk.Get([]byte(nonce)) != nil {
			return nil
		}
		fresh = true
		var v [8]byte
		binary.BigEndian.PutUint64(v[:], uint64(expiry.Add(time.Second).Unix()))
		return bk.Put([]byte(nonce), v[:])
	})
	return fresh, err
}

// signingKey returns the requestState signing key kept in the store, creating it on first
// use, so a requestState issued before a restart still verifies after it.
func (b *boltTaskStore) signingKey() ([]byte, error) {
	var key []byte
	err := b.db.Update(func(tx *bolt.Tx) error {
		bk := tx.Bucket(boltMetaBucket)
		if k := bk.Get(boltSigningKey); len(k) == 32 {
			key = append([]byte{}, k...)
			return nil
		}
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return err
		}
		return bk.Put(boltSigningKey, key)
	})
	return key, err
}

func (b *boltTaskStore) close() error {
	if err := b.db.Close(); err != nil && !errors.Is(err, bolt.ErrDatabaseNotOpen) {
		return fmt.Errorf("close task store: %w", err)
	}
	return nil
}
