package ids_test

import (
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

func TestNewIsVersion7AndUnique(t *testing.T) {
	seen := map[ids.ID]bool{}
	for i := 0; i < 10000; i++ {
		id := ids.New()
		if id[6]>>4 != 7 {
			t.Fatalf("version nibble is %x, want 7", id[6]>>4)
		}
		if id[8]>>6 != 0b10 {
			t.Fatalf("variant bits are %b, want 10", id[8]>>6)
		}
		if seen[id] {
			t.Fatalf("duplicate id %s", id)
		}
		seen[id] = true
	}
}

func TestLaterIdsSortAfterEarlierOnes(t *testing.T) {
	base := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var made []ids.ID
	for i := 0; i < 50; i++ {
		made = append(made, ids.NewAt(base.Add(time.Duration(i)*time.Millisecond)))
	}
	sorted := append([]ids.ID(nil), made...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].String() < sorted[j].String() })
	for i := range made {
		if made[i] != sorted[i] {
			t.Fatalf("id %d is out of order", i)
		}
	}
}

func TestTimeIsStoredInTheId(t *testing.T) {
	at := time.Date(2026, 12, 8, 12, 34, 56, 789_000_000, time.UTC)
	if got := ids.NewAt(at).Time(); !got.Equal(at) {
		t.Errorf("Time() = %v, want %v", got, at)
	}
}

func TestStringAndParseRoundTrip(t *testing.T) {
	id := ids.New()
	s := id.String()
	if len(s) != 36 {
		t.Fatalf("len = %d", len(s))
	}
	back, err := ids.Parse(s)
	if err != nil || back != id {
		t.Fatalf("Parse(%q) = %v, %v", s, back, err)
	}
	upper, err := ids.Parse("0192F3A4-5B6C-7D8E-9F01-23456789ABCD")
	if err != nil || upper.String() != "0192f3a4-5b6c-7d8e-9f01-23456789abcd" {
		t.Errorf("upper case: %v, %v", upper, err)
	}
}

func TestParseRejectsBadInput(t *testing.T) {
	for _, s := range []string{
		"", "nope", "0192f3a4-5b6c-7d8e-9f01-23456789abc", "0192f3a4-5b6c-7d8e-9f01-23456789abcde",
		"0192f3a45b6c7d8e9f0123456789abcd", "0192f3a4-5b6c-7d8e-9f01-23456789abcg", "{0192f3a4-5b6c-7d8e-9f01-2345678abcd}",
	} {
		if _, err := ids.Parse(s); err == nil {
			t.Errorf("Parse(%q) should fail", s)
		}
	}
}

func TestJSONAndScan(t *testing.T) {
	id := ids.New()
	b, err := json.Marshal(map[string]ids.ID{"id": id})
	if err != nil || string(b) != `{"id":"`+id.String()+`"}` {
		t.Fatalf("Marshal = %s, %v", b, err)
	}
	var out map[string]ids.ID
	if err := json.Unmarshal(b, &out); err != nil || out["id"] != id {
		t.Fatalf("Unmarshal = %v, %v", out, err)
	}

	var a, b2, c ids.ID
	if err := a.Scan(id.String()); err != nil || a != id {
		t.Errorf("Scan(string) = %v, %v", a, err)
	}
	if err := b2.Scan(id[:]); err != nil || b2 != id {
		t.Errorf("Scan(16 bytes) = %v, %v", b2, err)
	}
	if err := c.Scan([16]byte(id)); err != nil || c != id {
		t.Errorf("Scan([16]byte) = %v, %v", c, err)
	}
	if err := a.Scan(nil); err == nil {
		t.Error("Scan(nil) should fail")
	}
	if err := a.Scan(42); err == nil {
		t.Error("Scan(int) should fail")
	}
}
