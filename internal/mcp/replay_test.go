package mcp

import (
	"fmt"
	"testing"
)

// The one difference to idp-web's copy: its table lets everything in when it is full of ids that are still valid, this one lets
// nothing in. An id that could not be remembered could be presented again.
func TestAFullReplayTableRefusesAndExpiredIdsMakeRoom(t *testing.T) {
	defer func(n int) { maxSeen = n }(maxSeen)
	maxSeen = 8
	v := vectorVerifier(t)
	const now = 1000
	for i := range 7 {
		if !v.first(fmt.Sprint("valid", i), now+60, now) {
			t.Fatalf("id %d of 8 was refused", i)
		}
	}
	if !v.first("short", now+5, now) {
		t.Fatal("the last place was refused")
	}
	if v.first("one more", now+60, now) {
		t.Error("a full table let an id in that it could not remember")
	}
	if v.first("valid0", now+60, now) {
		t.Error("a full table forgot an id that is still valid")
	}
	if !v.first("one more", now+60, now+10) {
		t.Error("an expired id did not make room")
	}
	if len(v.seen) > maxSeen {
		t.Errorf("%d ids are remembered, more than %d", len(v.seen), maxSeen)
	}
}
