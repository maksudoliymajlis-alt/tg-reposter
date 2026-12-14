package reader

import (
	"slices"
	"testing"
	"time"

	"github.com/gotd/td/tg"
)

func TestChannelIDConversion(t *testing.T) {
	cases := []struct {
		botID     int64
		mtprotoID int64
		ok        bool
	}{
		{-1001234567890, 1234567890, true},
		{-1000109876543, 109876543, true},
		{-1002147483647, 2147483647, true},
		{123456789, 0, false},
		{-1000000000000, 0, false},
	}

	for _, tc := range cases {
		gotID, gotOK := ToMTProtoChannelID(tc.botID)
		if gotOK != tc.ok || gotID != tc.mtprotoID {
			t.Fatalf("ToMTProtoChannelID(%d) = (%d, %v), want (%d, %v)", tc.botID, gotID, gotOK, tc.mtprotoID, tc.ok)
		}
		if tc.ok {
			roundTrip := ToBotAPIChannelID(gotID)
			if roundTrip != tc.botID {
				t.Fatalf("ToBotAPIChannelID(%d) = %d, want %d", gotID, roundTrip, tc.botID)
			}
		}
	}
}

func TestDigitsOnly(t *testing.T) {
	if got := digitsOnly(" 12-34 5\n"); got != "12345" {
		t.Fatalf("digitsOnly = %q, want 12345", got)
	}
}

func TestFilterIDsAfter(t *testing.T) {
	got := filterIDsAfter([]int{15, 10, 12, 12, 0, -5, 18}, 12)
	want := []int{15, 18}
	if !slices.Equal(got, want) {
		t.Fatalf("filterIDsAfter = %v, want %v", got, want)
	}
}

func TestExtractForwardedDMIDsAndLookup(t *testing.T) {
	upd := &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateMessageID{ID: 701, RandomID: 1},
			&tg.UpdateMessageID{ID: 702, RandomID: 2},
			&tg.UpdateNewMessage{Message: &tg.Message{ID: 702}},
		},
	}
	ids := extractForwardedDMIDs(upd)
	if !slices.Equal(ids, []int64{701, 702}) {
		t.Fatalf("extractForwardedDMIDs = %v, want [701 702]", ids)
	}

	mgr := NewManager(nil, nil, 0, "", "", nil)
	mgr.recordForwardedDM(701, -100111)
	mgr.recordForwardedDM(702, -100222)
	if src, ok := mgr.LookupDMChannel(701); !ok || src != -100111 {
		t.Fatalf("LookupDMChannel(701) = (%d, %v)", src, ok)
	}
	if src, ok := mgr.LookupDMChannel(702); !ok || src != -100222 {
		t.Fatalf("LookupDMChannel(702) = (%d, %v)", src, ok)
	}
}

func TestFilterCleanableDMIDsAndAlertCooldown(t *testing.T) {
	cutoff := 1000
	var oldFwd tg.Message
	oldFwd.ID = 10
	oldFwd.Date = 900
	oldFwd.SetFwdFrom(tg.MessageFwdHeader{})

	var newFwd tg.Message
	newFwd.ID = 11
	newFwd.Date = 1100
	newFwd.SetFwdFrom(tg.MessageFwdHeader{})

	var pinnedFwd tg.Message
	pinnedFwd.ID = 12
	pinnedFwd.Date = 500
	pinnedFwd.SetPinned(true)
	pinnedFwd.SetFwdFrom(tg.MessageFwdHeader{})

	var directCmd tg.Message
	directCmd.ID = 13
	directCmd.Date = 500

	delIDs, minID := filterCleanableDMIDs([]*tg.Message{&newFwd, &oldFwd, &pinnedFwd, &directCmd}, cutoff)
	if minID != 10 || !slices.Equal(delIDs, []int{10}) {
		t.Fatalf("expected only old non-pinned forward id=10 and minID=10, got del=%v minID=%d", delIDs, minID)
	}

	alerts := 0
	mgr := NewManager(nil, nil, 0, "", "", func(string) { alerts++ })
	mgr.alertOnce("k1", 1*time.Hour, "first")
	mgr.alertOnce("k1", 1*time.Hour, "duplicate within cooldown")
	mgr.alertOnce("k2", 1*time.Hour, "second key")
	if alerts != 2 {
		t.Fatalf("expected 2 alerts with deduplicated cooldown, got %d", alerts)
	}
}
