package mcp

import (
	"fmt"
	"strings"
)

func annotateSearch(res any) any {
	doc, ok := res.(map[string]any)
	if !ok {
		return res
	}

	var notes []string
	switch doc["status"] {
	case "abstain":
		note := "ABSTAIN: no supporting memories found for this query"
		if reason, _ := doc["reason"].(string); reason != "" {
			note += ". Reason: " + reason
		}
		notes = append(notes, note)
	case "weak":
		notes = append(notes, "WEAK EVIDENCE: no stored memory strongly matches this query; these results may be unrelated")
	case "conflict":
		notes = append(notes, conflictNotes(doc["conflicts"])...)
	}

	if results, ok := doc["results"].([]any); ok {
		for _, item := range results {
			result, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if rn := resultNotes(result); len(rn) > 0 {
				result["notes"] = rn
			}
		}
	}

	if len(notes) > 0 {
		doc["notes"] = notes
	}
	return doc
}

func conflictNotes(raw any) []string {
	conflicts, _ := raw.([]any)
	notes := make([]string, 0, len(conflicts)+1)
	notes = append(notes, "CONFLICT: memories disagree and no value is known to be current")
	for _, c := range conflicts {
		conflict, ok := c.(map[string]any)
		if !ok {
			continue
		}
		slot, _ := conflict["slot"].(string)
		line := fmt.Sprintf("CONFLICT on %q:", slot)
		if slot == "" {
			line = "CONFLICT between statements:"
		}
		values, _ := conflict["values"].([]any)
		for i, v := range values {
			entry, ok := v.(map[string]any)
			if !ok {
				continue
			}
			if i > 0 {
				line += " vs"
			}
			value, _ := entry["value"].(string)
			id, _ := entry["memory_id"].(string)
			line += fmt.Sprintf(" %q (memory %s)", value, id)
		}
		notes = append(notes, line)
	}
	return notes
}

func resultNotes(result map[string]any) []string {
	var notes []string
	if sup, _ := result["superseded"].(bool); sup {
		note := "SUPERSEDED: a newer memory replaces this one"
		if by, _ := result["superseded_by"].(string); by != "" {
			note = "SUPERSEDED by memory " + by
		}
		notes = append(notes, note)
	}
	by, _ := result["replaced_by"].(string)
	switch result["outdated"] {
	case "question":
		notes = append(notes, "OUTDATED FOR THIS QUESTION: memory "+by+
			" replaces the part of this memory the question is about; its other statements still hold")
	case "note":
		notes = append(notes, "OUTDATED: every statement of this memory is replaced; memory "+by+" is current")
	}
	replaced, _ := result["outdated_statements"].([]any)
	for _, r := range replaced {
		st, ok := r.(map[string]any)
		if !ok {
			continue
		}
		text, _ := st["text"].(string)
		now, _ := st["replacement"].(string)
		id, _ := st["replaced_by"].(string)
		since, _ := st["since"].(string)
		note := fmt.Sprintf("OUTDATED STATEMENT %q: replaced by %q (memory %s", text, now, id)
		if len(since) >= 10 {
			note += ", " + since[:10]
		}
		notes = append(notes, note+")")
	}
	stale, _ := result["stale_claims"].([]any)
	for _, s := range stale {
		claim, ok := s.(map[string]any)
		if !ok {
			continue
		}
		slot, _ := claim["slot"].(string)
		value, _ := claim["value"].(string)
		current, _ := claim["current_value"].(string)
		by, _ := claim["superseded_by"].(string)
		notes = append(notes, fmt.Sprintf("STALE CLAIM %q = %q; current value is %q (memory %s)", slot, value, current, by))
	}
	replaces, _ := result["replaces"].([]any)
	for _, r := range replaces {
		if left, ok := r.(map[string]any); ok {
			notes = append(notes, replacesNote(left))
		}
	}
	return notes
}

func replacesNote(left map[string]any) string {
	id, _ := left["id"].(string)
	note := "REPLACES memory " + id
	if on, _ := left["occurred_at"].(string); len(on) >= 10 {
		note += " (" + on[:10] + ")"
	}
	reason := "as outdated for this question; its other statements may still hold"
	if left["outdated"] == "note" {
		reason = "because every statement of it is replaced"
	}
	statements, _ := left["statements"].([]any)
	quoted := make([]string, len(statements))
	for i, s := range statements {
		quoted[i] = fmt.Sprintf("%q", s)
	}
	return note + ", left out " + reason + ". It said: " + strings.Join(quoted, "; ")
}
