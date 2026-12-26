package telemetry

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

const (
	maxPending       = 2048
	maxQueueBytes    = 64 << 20
	queueWriteBudget = 8 << 20
	queueDiskReserve = 256 << 20
)

var (
	metaBucket       = []byte("identity")
	pendingBucket    = []byte("pending")
	counterKey       = []byte("counter")
	errExpiredReport = errors.New("expired telemetry report retained")
	errQueueFull     = errors.New("telemetry queue is full")
	errQueueDisk     = errors.New("telemetry queue needs more free disk space")
)

type Queue struct {
	db       *bolt.DB
	identity Identity
	key      ed25519.PrivateKey
	send     sync.Mutex
	freeDisk func(string) (uint64, error)
}

func randomID() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func MachineID(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	if err := checkQueueDisk(diskAvailable, dir); err != nil {
		return "", err
	}
	machine, err := bolt.Open(filepath.Join(dir, "machine.db"), 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return "", err
	}
	var machineID string
	err = machine.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(metaBucket)
		if err != nil {
			return err
		}
		machineID = string(b.Get([]byte("machine")))
		if machineID != "" {
			return nil
		}
		machineID = randomID()
		return b.Put([]byte("machine"), []byte(machineID))
	})
	closeErr := machine.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	return machineID, nil
}

func OpenQueue(dir string, role Role) (*Queue, error) {
	return OpenInstanceQueue(dir, string(role), role)
}

func OpenInstanceQueue(dir, instance string, role Role) (*Queue, error) {
	return OpenSharedQueue(dir, dir, instance, role)
}

func OpenSharedQueue(dir, machineDir, instance string, role Role) (*Queue, error) {
	if !role.valid() || !networkName.MatchString(instance) {
		return nil, errors.New("invalid queue identity")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if err := checkQueueDisk(diskAvailable, dir); err != nil {
		return nil, err
	}

	db, err := bolt.Open(filepath.Join(dir, instance+".db"), 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	db.AllocSize = 1 << 20
	q := &Queue{db: db, freeDisk: diskAvailable}
	err = db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(metaBucket)
		if err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(pendingBucket); err != nil {
			return err
		}
		if raw := b.Get([]byte("id")); raw != nil {
			if err := json.Unmarshal(raw, &q.identity); err != nil {
				return err
			}
			seed := b.Get([]byte("seed"))
			if !q.identity.valid() || q.identity.Role != role || len(seed) != ed25519.SeedSize {
				return errors.New("invalid saved queue identity")
			}
			q.key = ed25519.NewKeyFromSeed(seed)
			return nil
		}
		machineID, err := MachineID(machineDir)
		if err != nil {
			return err
		}
		q.identity = Identity{Machine: machineID, Instance: randomID(), Role: role, Epoch: 1}
		_, q.key, err = ed25519.GenerateKey(nil)
		if err != nil {
			return err
		}
		raw, _ := json.Marshal(q.identity)
		if err := b.Put([]byte("id"), raw); err != nil {
			return err
		}
		return b.Put([]byte("seed"), q.key.Seed())
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return q, nil
}

func (q *Queue) Close() error {
	defer clear(q.key)
	return q.db.Close()
}

func (q *Queue) PublicKey() ed25519.PublicKey { return q.key.Public().(ed25519.PublicKey) }

func (q *Queue) Enrollment(scope Scope) Enrollment {
	e := Enrollment{Scope: scope, Identity: q.identity, Version: Version, Key: q.PublicKey()}
	e.Signature = ed25519.Sign(q.key, e.signingBytes())
	return e
}

func checkQueueDisk(freeDisk func(string) (uint64, error), dir string) error {
	free, err := freeDisk(dir)
	if err != nil {
		return err
	}
	if free < queueDiskReserve+queueWriteBudget {
		return errQueueDisk
	}
	return nil
}

func (q *Queue) Append(scope Scope, kind Kind, at time.Time, window time.Duration, p Payload) (Report, error) {
	return q.sign(scope, kind, at, window, p, true)
}

// Stamp signs a report under the next counter and does not queue it.
func (q *Queue) Stamp(scope Scope, kind Kind, at time.Time, p Payload) (Report, error) {
	return q.sign(scope, kind, at, 0, p, false)
}

func (q *Queue) sign(scope Scope, kind Kind, at time.Time, window time.Duration, p Payload, keep bool) (Report, error) {
	var r Report
	err := q.db.Update(func(tx *bolt.Tx) error {
		meta, queue := tx.Bucket(metaBucket), tx.Bucket(pendingBucket)
		if keep && queue.Stats().KeyN >= maxPending || tx.Size() > maxQueueBytes-queueWriteBudget {
			return errQueueFull
		}
		if err := checkQueueDisk(q.freeDisk, filepath.Dir(q.db.Path())); err != nil {
			return err
		}
		scopeBytes, _ := json.Marshal(scope)
		if saved := meta.Get([]byte("scope")); saved != nil && !bytes.Equal(saved, scopeBytes) {
			return errors.New("queue belongs to another network or genesis")
		}
		if err := meta.Put([]byte("scope"), scopeBytes); err != nil {
			return err
		}
		counter := uint64(1)
		if prev := meta.Get(counterKey); prev != nil {
			counter = binary.BigEndian.Uint64(prev) + 1
		}
		var err error
		r, err = NewReport(scope, q.identity, counter, kind, at, window, p)
		if err != nil {
			return err
		}
		r.Sign(q.key)
		raw, err := json.Marshal(r)
		if err != nil {
			return err
		}
		if len(raw) > MaxBody {
			return errors.New("signed report exceeds the transport limit")
		}
		k := binary.BigEndian.AppendUint64(nil, counter)
		if keep {
			if err := queue.Put(k, raw); err != nil {
				return err
			}
		}
		return meta.Put(counterKey, k)
	})
	return r, err
}

func (q *Queue) Deliver(ctx context.Context, send func(context.Context, Report) error) error {
	q.send.Lock()
	defer q.send.Unlock()
	var skipped []byte
	for ctx.Err() == nil {
		var k, raw []byte
		if err := q.db.View(func(tx *bolt.Tx) error {
			cursor := tx.Bucket(pendingBucket).Cursor()
			first, value := cursor.First()
			if skipped != nil {
				first, value = cursor.Seek(skipped)
				if bytes.Equal(first, skipped) {
					first, value = cursor.Next()
				}
			}
			k, raw = bytes.Clone(first), bytes.Clone(value)
			return nil
		}); err != nil {
			return err
		}
		if k == nil {
			if skipped != nil {
				return errExpiredReport
			}
			return nil
		}
		var r Report
		if err := json.Unmarshal(raw, &r); err != nil {
			return err
		}
		if err := send(ctx, r); errors.Is(err, errExpiredReport) {
			skipped = k
			continue
		} else if err != nil {
			return err
		}
		if err := q.db.Update(func(tx *bolt.Tx) error {
			if err := checkQueueDisk(q.freeDisk, filepath.Dir(q.db.Path())); err != nil {
				return err
			}
			return tx.Bucket(pendingBucket).Delete(k)
		}); err != nil {
			return err
		}
	}
	return ctx.Err()
}
