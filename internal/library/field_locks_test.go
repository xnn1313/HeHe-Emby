package library

import "testing"

func TestLockSetRoundTripAndFilter(t *testing.T) {
	s, err := ParseLockSet(`["overview","name"]`)
	if err != nil {
		t.Fatal(err)
	}
	if s.Marshal() != `["name","overview"]` {
		t.Fatalf("marshal = %s", s.Marshal())
	}
	update := map[string]any{"name": "X", "overview": "Y", "genres": []string{"a"}}
	applied, skipped := s.FilterScraped(update)
	if len(applied) != 1 || applied[0] != "genres" || len(skipped) != 2 {
		t.Fatalf("applied=%v skipped=%v", applied, skipped)
	}
	if _, ok := update["name"]; ok {
		t.Fatal("locked field not dropped")
	}
	if err := s.Set("bogus", true); err == nil {
		t.Fatal("unknown field accepted")
	}
}

func TestLockChanged(t *testing.T) {
	s := LockSet{}
	newly := s.LockChanged(
		map[string]any{"name": "A", "overview": "o"},
		map[string]any{"name": "B", "overview": "o", "unknown": 1},
	)
	if len(newly) != 1 || newly[0] != "name" || !s.IsLocked("name") {
		t.Fatalf("newly=%v set=%v", newly, s.List())
	}
}
