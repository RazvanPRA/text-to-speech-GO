package storetest

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// S7: pairing codes, device lookup and the per-device job quota.
var securityCases = []struct {
	name string
	f    func(*testing.T, store.Store)
}{
	{"PairingRedeem", testPairingRedeem},
	{"PairingBurnsAfterFailures", testPairingBurn},
	{"PairingExpires", testPairingExpires},
	{"PairingReplacedByNewer", testPairingReplaced},
	{"DeviceByID", testDeviceByID},
	{"JobQuotaActive", testJobQuotaActive},
	{"JobQuotaPerHour", testJobQuotaPerHour},
	{"JobQuotaConcurrent", testJobQuotaConcurrent},
}

func hash32(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

var pairBase = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

func redeem(code, token string, now time.Time) store.PairRedeem {
	return store.PairRedeem{CodeHash: hash32(code), Name: "Pixel 7", TokenHash: hash32(token), MaxFailures: 5, Now: now}
}

func testPairingRedeem(t *testing.T, s store.Store) {
	id, err := s.CreatePairing(ctx, hash32("123456"), pairBase.Add(5*time.Minute))
	must(t, err)
	if _, err := s.RedeemPairing(ctx, redeem("000000", "t0", pairBase)); !errors.Is(err, store.ErrBadCode) {
		t.Fatalf("wrong code: %v", err)
	}
	d, err := s.RedeemPairing(ctx, redeem("123456", "t1", pairBase.Add(time.Minute)))
	must(t, err)
	if d.ID == "" || d.Name != "Pixel 7" || !bytes.Equal(d.TokenHash, hash32("t1")) {
		t.Fatalf("device %+v", d)
	}
	got, err := s.DeviceByTokenHash(ctx, hash32("t1"))
	must(t, err)
	if got.ID != d.ID {
		t.Fatalf("token lookup %+v", got)
	}
	p, err := s.GetPairing(ctx, id)
	must(t, err)
	if p.DeviceID != d.ID || p.Failures != 1 {
		t.Fatalf("pairing %+v", p)
	}
	// A code works once.
	if _, err := s.RedeemPairing(ctx, redeem("123456", "t2", pairBase.Add(time.Minute))); !errors.Is(err, store.ErrBadCode) {
		t.Fatalf("reuse: %v", err)
	}
	// Removing the device drops its pairing row.
	must(t, s.DeleteDevice(ctx, d.ID))
	if _, err := s.GetPairing(ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("pairing after device removal: %v", err)
	}
	if _, err := s.RedeemPairing(ctx, redeem("123456", "t3", pairBase.Add(time.Minute))); !errors.Is(err, store.ErrBadCode) {
		t.Fatalf("redeem after removal: %v", err)
	}
}

func testPairingBurn(t *testing.T, s store.Store) {
	id, err := s.CreatePairing(ctx, hash32("123456"), pairBase.Add(5*time.Minute))
	must(t, err)
	for i := range 5 {
		if _, err := s.RedeemPairing(ctx, redeem("999999", "t", pairBase)); !errors.Is(err, store.ErrBadCode) {
			t.Fatalf("wrong code %d: %v", i, err)
		}
	}
	// Burned: even the right code fails now.
	if _, err := s.RedeemPairing(ctx, redeem("123456", "t", pairBase)); !errors.Is(err, store.ErrBadCode) {
		t.Fatalf("right code after burn: %v", err)
	}
	p, err := s.GetPairing(ctx, id)
	must(t, err)
	if p.Failures != 5 || p.DeviceID != "" {
		t.Fatalf("burned pairing %+v", p)
	}
	if list, _ := s.ListDevices(ctx); len(list) != 0 {
		t.Fatalf("devices created: %d", len(list))
	}
}

func testPairingExpires(t *testing.T, s store.Store) {
	_, err := s.CreatePairing(ctx, hash32("123456"), pairBase.Add(5*time.Minute))
	must(t, err)
	if _, err := s.RedeemPairing(ctx, redeem("123456", "t", pairBase.Add(5*time.Minute))); !errors.Is(err, store.ErrBadCode) {
		t.Fatalf("expired code: %v", err)
	}
}

func testPairingReplaced(t *testing.T, s store.Store) {
	old, err := s.CreatePairing(ctx, hash32("111111"), pairBase.Add(5*time.Minute))
	must(t, err)
	_, err = s.CreatePairing(ctx, hash32("222222"), pairBase.Add(5*time.Minute))
	must(t, err)
	if _, err := s.GetPairing(ctx, old); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("older pairing kept: %v", err)
	}
	if _, err := s.RedeemPairing(ctx, redeem("111111", "t1", pairBase)); !errors.Is(err, store.ErrBadCode) {
		t.Fatalf("older code: %v", err)
	}
	if _, err := s.RedeemPairing(ctx, redeem("222222", "t2", pairBase)); err != nil {
		t.Fatalf("newer code: %v", err)
	}
	if err := s.DeletePairing(ctx, old); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("delete unknown: %v", err)
	}
}

func testDeviceByID(t *testing.T, s store.Store) {
	d, err := s.CreateDevice(ctx, "a", []byte("ha"))
	must(t, err)
	got, err := s.DeviceByID(ctx, d.ID)
	must(t, err)
	if got.Name != "a" {
		t.Fatalf("device %+v", got)
	}
	must(t, s.DeleteDevice(ctx, d.ID))
	if _, err := s.DeviceByID(ctx, d.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
}

func quotaJob(id, device string, q store.Quota) store.NewJob {
	nj := newJob(id, device)
	nj.Quota = q
	return nj
}

func testJobQuotaActive(t *testing.T, s store.Store) {
	d, err := s.CreateDevice(ctx, "a", []byte("ha"))
	must(t, err)
	q := store.Quota{MaxActive: 2}
	for _, id := range []string{"j1", "j2"} {
		_, _, err := s.CreateJob(ctx, quotaJob(id, d.ID, q))
		must(t, err)
	}
	if _, _, err := s.CreateJob(ctx, quotaJob("j3", d.ID, q)); !errors.Is(err, store.ErrTooManyJobs) {
		t.Fatalf("third job: %v", err)
	}
	// A known id is idempotent, whatever the quota.
	if _, created, err := s.CreateJob(ctx, quotaJob("j1", d.ID, q)); err != nil || created {
		t.Fatalf("known id: %v %v", created, err)
	}
	// Another device has its own quota; unbound jobs have none.
	e, err := s.CreateDevice(ctx, "b", []byte("hb"))
	must(t, err)
	if _, _, err := s.CreateJob(ctx, quotaJob("k1", e.ID, q)); err != nil {
		t.Fatalf("other device: %v", err)
	}
	must(t, s.CancelJob(ctx, "j1"))
	if _, _, err := s.CreateJob(ctx, quotaJob("j3", d.ID, q)); err != nil {
		t.Fatalf("after cancel: %v", err)
	}
}

func testJobQuotaPerHour(t *testing.T, s store.Store) {
	d, err := s.CreateDevice(ctx, "a", []byte("ha"))
	must(t, err)
	q := store.Quota{MaxActive: 10, MaxPerHour: 3}
	// Open-then-cancel loops still count: cancelled jobs use up the hour.
	for _, id := range []string{"j1", "j2", "j3"} {
		_, _, err := s.CreateJob(ctx, quotaJob(id, d.ID, q))
		must(t, err)
		must(t, s.CancelJob(ctx, id))
	}
	if _, _, err := s.CreateJob(ctx, quotaJob("j4", d.ID, q)); !errors.Is(err, store.ErrJobRate) {
		t.Fatalf("fourth job this hour: %v", err)
	}
	if n, _ := s.CountActiveJobs(ctx, d.ID); n != 0 {
		t.Fatalf("active %d", n)
	}
}

func testJobQuotaConcurrent(t *testing.T, s store.Store) {
	d, err := s.CreateDevice(ctx, "a", []byte("ha"))
	must(t, err)
	q := store.Quota{MaxActive: 2}
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, errs[i] = s.CreateJob(ctx, quotaJob(fmt.Sprintf("c%d", i), d.ID, q))
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, store.ErrTooManyJobs):
		default:
			t.Fatalf("unexpected: %v", err)
		}
	}
	n, err := s.CountActiveJobs(ctx, d.ID)
	must(t, err)
	if ok != 2 || n != 2 {
		t.Fatalf("created %d, active %d; want 2", ok, n)
	}
}
