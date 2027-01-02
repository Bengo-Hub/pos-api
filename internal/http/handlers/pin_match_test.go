package handlers

import (
	"testing"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/bengobox/pos-service/internal/ent"
)

// The fingerprint only says whom to ask first: a right PIN signs the right person in with it, without
// it and with one left over from an older PIN, and a wrong PIN signs nobody in.
func TestStaffByPIN(t *testing.T) {
	tenant := uuid.New()
	person := func(pin, fingerprintOf string) *ent.StaffMember {
		hash, err := bcrypt.GenerateFromPassword([]byte(pin), bcrypt.MinCost)
		if err != nil {
			t.Fatal(err)
		}
		h := string(hash)
		m := &ent.StaffMember{ID: uuid.New(), TenantID: tenant, UserID: uuid.New(), PinHash: &h}
		if fingerprintOf != "" {
			f := pinFastHash(tenant, m.UserID, fingerprintOf)
			m.PinFastHash = &f
		}
		return m
	}
	known, bare, changed := person("4821", "4821"), person("7350", ""), person("9164", "2087")
	team := []*ent.StaffMember{{ID: uuid.New(), UserID: uuid.New()}, bare, changed, known}

	for _, c := range []struct {
		why, pin string
		want     *ent.StaffMember
	}{
		{"fingerprint on file", "4821", known},
		{"no fingerprint yet", "7350", bare},
		{"fingerprint of an older PIN", "9164", changed},
		{"the older PIN itself", "2087", nil},
		{"nobody's PIN", "5502", nil},
	} {
		if got := staffByPIN(team, tenant, c.pin); got != c.want {
			t.Errorf("%s: got %v, want %v", c.why, got, c.want)
		}
	}
}

// A limited manager lands on an outlet they hold; everybody else on the one they asked for.
func TestOutletWithinLimit(t *testing.T) {
	asked, held := uuid.New(), uuid.New()
	if got := outletWithinLimit(asked, nil); got != asked {
		t.Errorf("no limit: %v", got)
	}
	if got := outletWithinLimit(asked, []string{held.String(), asked.String()}); got != asked {
		t.Errorf("asked for one they hold: %v", got)
	}
	if got := outletWithinLimit(asked, []string{held.String()}); got != held {
		t.Errorf("asked for one they do not hold: %v", got)
	}
}
