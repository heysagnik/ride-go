package leaderboard

import "testing"

func intp(v int) *int { return &v }

func rows(n int) []RankedRow {
	out := make([]RankedRow, n)
	for i := range out {
		out[i] = RankedRow{UserID: string(rune('a' + i)), Name: string(rune('A' + i)), Amount: float64(1000 - i*10), Place: i + 1}
	}
	return out
}

func TestViewerInsideTheTopList(t *testing.T) {
	day := "2026-11-20"
	data := rows(5)
	data[2].PreviousPlace = intp(5)
	b := Build(&day, data, "c", floatp(990))
	if len(b.Top) != 5 || b.Me != nil {
		t.Fatalf("top %d, me %v", len(b.Top), b.Me)
	}
	if b.You == nil || b.You.Rank != 3 || *b.You.Change != 2 || *b.You.BehindBy != 10 {
		t.Fatalf("standing: %+v", b.You)
	}
	if !b.Top[2].IsYou || b.Top[0].IsYou {
		t.Fatal("only the viewer is flagged")
	}
}

func TestViewerOutsideTheTopList(t *testing.T) {
	data := append(rows(10), RankedRow{UserID: "me", Name: "Me", Amount: 400, Place: 14})
	b := Build(nil, data, "me", floatp(450.5))
	if len(b.Top) != 10 {
		t.Fatalf("top list should stay at 10, got %d", len(b.Top))
	}
	if b.Me == nil || b.Me.Rank != 14 {
		t.Fatalf("own entry: %+v", b.Me)
	}
	if b.You == nil || *b.You.BehindBy != 50.5 || b.You.Change != nil {
		t.Fatalf("standing: %+v", b.You)
	}
}

func TestFirstPlaceHasNobodyAhead(t *testing.T) {
	b := Build(nil, rows(3), "a", nil)
	if b.You == nil || b.You.Rank != 1 || b.You.BehindBy != nil {
		t.Fatalf("standing: %+v", b.You)
	}
}

func TestUnrankedViewer(t *testing.T) {
	b := Build(nil, rows(3), "nobody", nil)
	if b.You != nil || b.Me != nil || len(b.Top) != 3 {
		t.Fatalf("unranked viewer: %+v", b)
	}
	empty := Build(nil, nil, "x", nil)
	if empty.Top == nil || len(empty.Top) != 0 {
		t.Fatal("an empty board must serialise its list as [] not null")
	}
}

func floatp(v float64) *float64 { return &v }
