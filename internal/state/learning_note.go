package state

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"q-agent/internal/learning"
)

// Markdown renders a reference note and its complete citations from the
// authorized snapshot. An empty result means it did not fit the limit.
func (hit LearningRecall) Markdown(policy *learning.ResearchSourcePolicy, now time.Time, limit int) string {
	if len(hit.Note.Title)+len(hit.Note.Summary) > limit {
		return ""
	}
	var text strings.Builder
	fmt.Fprintf(&text, "## Research question: %s\n\nSummary: %s\n\n", hit.Note.Title, hit.Note.Summary)
	if hit.Note.Draft {
		if hit.Note.LeadOnly {
			text.WriteString("Status: Lead only / unverified (candidate sources found, no matching excerpt).\n\n")
		} else {
			fmt.Fprintf(&text, "Status: Draft / unverified (source coverage %.0f%%).\n\n", 100*hit.Note.CoverageScore)
		}
		if text.Len() > limit {
			return ""
		}
	}
	for i, source := range hit.Sources {
		label := "Source"
		if hit.Note.LeadOnly {
			label = "Lead"
		}
		fmt.Fprintf(&text, "- %s %d: %s (read %s", label, i+1, source.CanonicalURI, source.FetchedAt.UTC().Format(time.DateOnly))
		if source.PublishedAt != nil {
			fmt.Fprintf(&text, ", published %s", source.PublishedAt.UTC().Format(time.DateOnly))
		}
		if source.Truncated {
			text.WriteString(", truncated")
		}
		if !source.Available() {
			text.WriteString(", historical excerpt; source no longer verified")
		}
		if !policy.Accepts(source, now) {
			text.WriteString(", outside current date policy")
		}
		text.WriteString(")\n")
		if text.Len() > limit {
			return ""
		}
		for j, item := range hit.Evidence {
			if item.SourceID == source.ID {
				fmt.Fprintf(&text, "  - Excerpt %d (bytes %d–%d): %s\n", j+1, item.Locator.Start, item.Locator.End, item.ExcerptOrSummary)
				if text.Len() > limit {
					return ""
				}
			}
		}
	}
	if hit.Note.LeadOnly {
		for i, uri := range hit.Note.CandidateURIs {
			fmt.Fprintf(&text, "- Candidate %d (unverified lead): %s\n", i+1, uri)
			if text.Len() > limit {
				return ""
			}
		}
	}
	for _, claim := range hit.Claims {
		if len(claim.Subject)+len(claim.Predicate)+len(claim.Object)+text.Len() > limit {
			return ""
		}
		fmt.Fprintf(&text, "\n- Claim [%s, confidence %.2f]: %s %s %s\n", claim.Status, claim.Confidence, claim.Subject, claim.Predicate, claim.Object)
		for _, link := range claim.Evidence {
			index := slices.IndexFunc(hit.Evidence, func(item learning.Evidence) bool { return item.ID == link.EvidenceID })
			fmt.Fprintf(&text, "  - Excerpt %d: %s\n", index+1, link.Relation)
			if text.Len() > limit {
				return ""
			}
		}
	}
	text.WriteByte('\n')
	if text.Len() > limit {
		return ""
	}
	return text.String()
}
