package domains

import (
	"os"
	"testing"
	"time"
)

// A year of renewals for every lifetime Let's Encrypt has announced: always in
// time, never early, and with the real expiry on record.
func TestRenewalFollowsTheCertificateLifetime(t *testing.T) {
	for _, days := range []int{90, 64, 45, 6} {
		life := time.Duration(days) * day
		t.Run(life.String(), func(t *testing.T) {
			fx := newLimitFixture(t, vYes, vNo)
			fx.orderer.handler = func(int, orderOpts) (string, error) {
				fx.orders = append(fx.orders, fx.clock)
				path := writeCertFor(t, t.TempDir(), "new.crt", []string{"example.com"}, fx.clock, fx.clock.Add(life))
				raw, err := os.ReadFile(path)
				return string(raw), err
			}
			for end := fx.clock.Add(365 * day); fx.clock.Before(end); fx.clock = fx.clock.Add(time.Hour) {
				fx.scanTick()
			}

			if len(fx.orders) < 4 {
				t.Fatalf("orders = %d", len(fx.orders))
			}
			for i, at := range fx.orders[1:] {
				if age := at.Sub(fx.orders[i]); age < life*2/3 || age > life*2/3+2*time.Hour {
					t.Fatalf("renewed at %v of %v", age, life)
				}
			}
			ssl := fx.domain("example.com")["cert"].(map[string]any)["ssl"].(map[string]any)
			want := fx.orders[len(fx.orders)-1].Add(life).Truncate(time.Second).UnixMilli()
			if got := int64(ssl["expiry"].(float64)); got != want {
				t.Fatalf("recorded expiry = %d, want %d", got, want)
			}
		})
	}
}

// Versions before this one recorded 90 days for any certificate.
func TestRenewalIgnoresAWrongRecord(t *testing.T) {
	fx := newLimitFixture(t, vYes, vNo)
	fx.err = nil
	issued := fx.clock
	path := writeCertFor(t, t.TempDir(), "example.com.crt", []string{"example.com"}, issued, issued.Add(45*day))
	fx.setDomains(map[string]any{"example.com": certRecord(float64(issued.Add(90*day).UnixMilli()), "", path)})

	fx.clock = issued.Add(29 * day)
	fx.scanTick()
	fx.ordered(t)
	fx.clock = issued.Add(30*day + time.Minute)
	fx.scanTick()
	fx.ordered(t, "example.com")
}

// A file that cannot be parsed leaves only the record to go by.
func TestRenewalOfAnUnreadableCertificate(t *testing.T) {
	fx := newLimitFixture(t, vYes, vNo)
	fx.err = nil
	path := t.TempDir() + "/example.com.crt"
	if err := os.WriteFile(path, []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	fx.setDomains(map[string]any{"example.com": certRecord(float64(fx.clock.Add(40*day).UnixMilli()), "", path)})
	fx.scanTick()
	fx.ordered(t)
	fx.clock = fx.clock.Add(11 * day)
	fx.scanTick()
	fx.ordered(t, "example.com")
}
