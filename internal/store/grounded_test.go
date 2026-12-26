package store

import (
	"context"
	"testing"
)

func TestValueInText(t *testing.T) {
	text := "Ledger moved to port 9200 last night.\nPayment terms are 14 days, rate 55/h."
	for value, want := range map[string]bool{
		"9200":         true,
		"port 9200":    true,
		"14 days":      true,
		"55/h":         true,
		"LEDGER":       true,
		"9100":         false,
		"920":          false,
		"port 9200 ok": false,
		"fourteen":     false,
		"":             false,
		" - ":          false,
	} {
		if got := ValueInText(value, text); got != want {
			t.Errorf("ValueInText(%q) = %v, want %v", value, got, want)
		}
	}
	for value, text := range map[string]string{
		"10:30":      "Team standup still at 10:00, retro at 9:30.",
		"2026-12-01": "Due 2026-01-12.",
		"south rack": "The south side holds the north rack.",
		"9200 port":  "Ledger moved to port 9200.",
	} {
		if ValueInText(value, text) {
			t.Errorf("ValueInText(%q, %q) = true for words the text never puts together", value, text)
		}
	}
}

func TestLLMClaimAuthorityFollowsItsText(t *testing.T) {
	ctx := context.Background()
	add := func(t *testing.T, st *Store, id, value string) {
		t.Helper()
		if err := st.AddClaims(ctx, id, []ClaimInput{{Slot: "relay.workers", Value: value}}, "llm"); err != nil {
			t.Fatalf("AddClaims: %v", err)
		}
	}
	conflicts := func(t *testing.T, st *Store) int {
		t.Helper()
		return count(t, st, "SELECT COUNT(*) FROM claims WHERE slot_key = 'relay.workers' AND conflict_group IS NOT NULL")
	}

	t.Run("a value from the text updates an older stated claim", func(t *testing.T) {
		st := openTest(t, nil)
		put(t, st, UpsertInput{ID: "config", Content: "relay.workers = 20", OccurredAt: strPtr("2026-01-01")})
		put(t, st, UpsertInput{ID: "prose", Content: "We settled on 40 workers for the relay.", OccurredAt: strPtr("2026-02-01")})
		add(t, st, "prose", "40")
		if got := supersededBy(t, st, "config"); got != "prose" || conflicts(t, st) != 0 {
			t.Fatalf("config superseded_by = %q with %d claims in conflict, want prose and none", got, conflicts(t, st))
		}
	})

	t.Run("a value the text lacks stays inferred", func(t *testing.T) {
		st := openTest(t, nil)
		put(t, st, UpsertInput{ID: "config", Content: "relay.workers = 20", OccurredAt: strPtr("2026-01-01")})
		put(t, st, UpsertInput{ID: "prose", Content: "We settled on forty workers for the relay.", OccurredAt: strPtr("2026-02-01")})
		add(t, st, "prose", "40")
		if got := supersededBy(t, st, "config"); got != "" || conflicts(t, st) != 2 {
			t.Fatalf("config superseded_by = %q with %d claims in conflict, want none and 2", got, conflicts(t, st))
		}
	})

	t.Run("an inferred memory does not update a stated claim", func(t *testing.T) {
		st := openTest(t, nil)
		put(t, st, UpsertInput{ID: "config", Content: "relay.workers = 20", OccurredAt: strPtr("2026-01-01")})
		put(t, st, UpsertInput{ID: "guess", Content: "I heard the relay has 40 workers now.", Authority: "inferred", OccurredAt: strPtr("2026-02-01")})
		add(t, st, "guess", "40")
		if got := supersededBy(t, st, "config"); got != "" || conflicts(t, st) != 2 {
			t.Fatalf("config superseded_by = %q with %d claims in conflict, want none and 2", got, conflicts(t, st))
		}
	})

	t.Run("a user memory does not update a system claim", func(t *testing.T) {
		st := openTest(t, nil)
		put(t, st, UpsertInput{ID: "policy", Content: "relay.workers = 20", Authority: "system", OccurredAt: strPtr("2026-01-01")})
		put(t, st, UpsertInput{ID: "prose", Content: "We settled on 40 workers for the relay.", OccurredAt: strPtr("2026-02-01")})
		add(t, st, "prose", "40")
		if got := supersededBy(t, st, "policy"); got != "" || conflicts(t, st) != 2 {
			t.Fatalf("policy superseded_by = %q with %d claims in conflict, want none and 2", got, conflicts(t, st))
		}
	})

	t.Run("an inferred memory does not update an older user memory read by the LLM", func(t *testing.T) {
		st := openTest(t, nil)
		put(t, st, UpsertInput{ID: "noted", Content: "We settled on 20 workers for the relay.", OccurredAt: strPtr("2026-01-01")})
		put(t, st, UpsertInput{ID: "guess", Content: "I heard the relay has 40 workers now.", Authority: "inferred", OccurredAt: strPtr("2026-02-01")})
		add(t, st, "noted", "20")
		add(t, st, "guess", "40")
		if got := supersededBy(t, st, "noted"); got != "" || conflicts(t, st) != 2 {
			t.Fatalf("noted superseded_by = %q with %d claims in conflict, want none and 2", got, conflicts(t, st))
		}
	})

	t.Run("authority follows the memory when it is rewritten unchanged", func(t *testing.T) {
		st := openTest(t, nil)
		put(t, st, UpsertInput{ID: "prose", Content: "We settled on 40 workers for the relay, maybe more.", OccurredAt: strPtr("2026-02-01")})
		add(t, st, "prose", "40")
		if err := st.AddClaims(ctx, "prose", []ClaimInput{{Slot: "relay.spares", Value: "6"}}, "llm"); err != nil {
			t.Fatal(err)
		}
		authorities := func() [2]int {
			return [2]int{
				count(t, st, "SELECT authority FROM claims WHERE memory_id = 'prose' AND slot_key = 'relay.workers'"),
				count(t, st, "SELECT authority FROM claims WHERE memory_id = 'prose' AND slot_key = 'relay.spares'"),
			}
		}
		if got := authorities(); got != [2]int{authorityUser, authorityInferred} {
			t.Fatalf("authorities = %v", got)
		}
		put(t, st, UpsertInput{ID: "prose", Content: "We settled on 40 workers for the relay, maybe more.", Authority: "system", OccurredAt: strPtr("2026-02-01")})
		if got := authorities(); got != [2]int{authoritySystem, authorityInferred} {
			t.Fatalf("after raising the memory: authorities = %v", got)
		}
		put(t, st, UpsertInput{ID: "prose", Content: "We settled on 40 workers for the relay, maybe more.", Authority: "inferred", OccurredAt: strPtr("2026-02-01")})
		if got := authorities(); got != [2]int{authorityInferred, authorityInferred} {
			t.Fatalf("after lowering the memory: authorities = %v", got)
		}
	})
}
