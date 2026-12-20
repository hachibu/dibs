package lock

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func FuzzDecode(f *testing.F) {
	f.Add([]byte(`{"owner":"alice","acquired_at":"2024-01-02T03:04:05Z","ttl_seconds":60}`), true)
	f.Add([]byte(`{"owner":"alice","acquired_at":"2024-01-02T03:04:05Z"}`), false)
	f.Add([]byte(``), true)
	f.Add([]byte(``), false)
	f.Add([]byte(`alice@laptop`), false)
	f.Add([]byte(`alice@laptop`), true)
	f.Add([]byte(`{"owner":"alice","acquired_at":"2024-01-02T03:`), true)
	f.Add([]byte(`{"owner":"alice","ttl_seconds":99999999999999999999999}`), true)
	f.Add([]byte(`{"owner":"alice","ttl_seconds":-30}`), true)
	f.Add([]byte(`{"owner":"","ttl_seconds":5}`), true)
	f.Add([]byte(`null`), true)

	f.Fuzz(func(t *testing.T, body []byte, strict bool) {
		l, err := decode(body, strict)
		if err != nil {
			if !strict || !errors.Is(err, ErrNotLock) {
				t.Fatalf("unexpected error %v (strict=%v)", err, strict)
			}

			return
		}

		if l == nil {
			t.Fatal("nil lock without error")
		}

		if strict && l.Owner == "" {
			t.Fatalf("strict decode returned an empty owner for %q", body)
		}

		// Calling the lease helpers must never panic, whatever was decoded.
		_ = l.Expired()
		_ = l.Remaining()
	})
}

func FuzzRoundTrip(f *testing.F) {
	f.Add("alice", int64(1700000000), 60)
	f.Add("a b\n\"c\"", int64(0), 0)
	f.Add("x", int64(-1), -5)
	f.Add("\xff\xfe", int64(1), 1<<30)

	f.Fuzz(func(t *testing.T, owner string, unix int64, ttl int) {
		if owner == "" {
			return // an ownerless lock is not a valid lock
		}

		in := Lock{Owner: owner, AcquiredAt: time.Unix(unix%1e10, 0).UTC(), TTLSeconds: ttl}

		body, err := json.Marshal(in)
		if err != nil {
			t.Skip("not marshalable:", err)
		}

		for _, strict := range []bool{true, false} {
			out, err := decode(body, strict)
			if err != nil {
				t.Fatalf("round trip failed (strict=%v) for %s: %v", strict, body, err)
			}

			if out.TTLSeconds != in.TTLSeconds || !out.AcquiredAt.Equal(in.AcquiredAt) {
				t.Fatalf("round trip changed %+v into %+v", in, *out)
			}

			// json.Marshal replaces invalid UTF-8, so the owner only survives when valid.
			var want Lock
			if err := json.Unmarshal(body, &want); err != nil {
				t.Fatal(err)
			}

			if out.Owner != want.Owner {
				t.Fatalf("owner %q became %q", want.Owner, out.Owner)
			}
		}
	})
}
