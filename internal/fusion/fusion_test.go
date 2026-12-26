package fusion

import (
	"math"
	"reflect"
	"testing"
)

func TestRRF(t *testing.T) {
	const k = 60.0
	tests := []struct {
		name string
		arms [][]string
		want []Ranked
	}{
		{"no arms", nil, []Ranked{}},
		{"only empty arms", [][]string{{}, nil}, []Ranked{}},
		{"single arm keeps order", [][]string{{"b", "a"}}, []Ranked{{"b", 1 / 61.0}, {"a", 1 / 62.0}}},
		{"agreement beats single arm", [][]string{{"a", "b"}, {"b", "c"}}, []Ranked{
			{"b", 1/62.0 + 1/61.0}, {"a", 1 / 61.0}, {"c", 1 / 62.0},
		}},
		{"empty arm ignored", [][]string{{}, {"a"}}, []Ranked{{"a", 1 / 61.0}}},
		{"duplicate within arm counts once", [][]string{{"a", "a", "b"}}, []Ranked{{"a", 1 / 61.0}, {"b", 1 / 62.0}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RRF(tt.arms, k)
			if len(got) != len(tt.want) {
				t.Fatalf("got %v want %v", got, tt.want)
			}
			for i := range got {
				if got[i].ID != tt.want[i].ID || math.Abs(got[i].Score-tt.want[i].Score) > 1e-12 {
					t.Fatalf("got %v want %v", got, tt.want)
				}
			}
		})
	}
}

func TestRRFTieBreaksByID(t *testing.T) {
	arms := [][]string{{"zeta", "alpha"}, {"alpha", "zeta"}}
	got := RRF(arms, 60)
	if got[0].ID != "alpha" || got[1].ID != "zeta" {
		t.Fatalf("tie not broken by ID ascending: %v", got)
	}
	if got[0].Score != got[1].Score {
		t.Fatalf("expected equal scores: %v", got)
	}
}

func TestRRFDeterministic(t *testing.T) {
	ids := []string{"m", "c", "x", "a", "q", "b", "z", "d"}
	arms := [][]string{ids[:5], ids[3:], {ids[7], ids[0], ids[2]}}
	first := RRF(arms, 60)
	for i := 0; i < 50; i++ {
		if got := RRF(arms, 60); !reflect.DeepEqual(got, first) {
			t.Fatalf("run %d differs: %v vs %v", i, got, first)
		}
	}
	shuffled := [][]string{arms[2], arms[0], arms[1]}
	if got := RRF(shuffled, 60); !reflect.DeepEqual(got, first) {
		t.Fatalf("arm order changed result: %v vs %v", got, first)
	}
}

func TestPack(t *testing.T) {
	cost := func(n int) int { return n }
	tests := []struct {
		name      string
		items     []int
		limit     int
		maxTokens int
		want      []int
	}{
		{"empty", nil, 5, 10, []int{}},
		{"no budget", []int{50, 60, 70}, 10, 0, []int{50, 60, 70}},
		{"negative budget means none", []int{50, 60}, 10, -1, []int{50, 60}},
		{"skip and continue", []int{4, 9, 3, 2}, 10, 10, []int{4, 3, 2}},
		{"first item kept over budget", []int{100, 1, 2}, 10, 10, []int{100}},
		{"first item kept then small fits", []int{100, 1}, 10, 101, []int{100, 1}},
		{"limit caps count", []int{1, 1, 1, 1}, 2, 0, []int{1, 1}},
		{"zero limit means uncapped", []int{1, 1, 1}, 0, 0, []int{1, 1, 1}},
		{"exact fit", []int{5, 5}, 10, 10, []int{5, 5}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Pack(tt.items, cost, tt.limit, tt.maxTokens)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %v want %v", got, tt.want)
			}
		})
	}
}

func TestPackNeverExceedsBudgetBeyondFirst(t *testing.T) {
	cost := func(n int) int { return n }
	items := []int{30, 8, 25, 1, 9, 40, 2, 7}
	for budget := 1; budget <= 60; budget++ {
		got := Pack(items, cost, 0, budget)
		if len(got) == 0 || got[0] != items[0] {
			t.Fatalf("budget %d: first item not kept: %v", budget, got)
		}
		total := 0
		for _, n := range got[1:] {
			total += n
		}
		if len(got) > 1 && got[0]+total > budget {
			t.Fatalf("budget %d exceeded: %v", budget, got)
		}
	}
}

func TestPackDeterministic(t *testing.T) {
	cost := func(s string) int { return len(s) }
	items := []string{"aaaa", "bb", "cccccc", "d", "eee"}
	first := Pack(items, cost, 3, 8)
	for i := 0; i < 20; i++ {
		if got := Pack(items, cost, 3, 8); !reflect.DeepEqual(got, first) {
			t.Fatalf("run %d differs: %v vs %v", i, got, first)
		}
	}
}
