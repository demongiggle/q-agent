package state

import (
	"fmt"
	"strings"
	"time"
	_ "time/tzdata" // Include timezone rules on minimal hosts.
)

func validateSchedule(v Schedule) error {
	if v.Kind != "reminder" && v.Kind != "agent" {
		return fmt.Errorf("kind must be reminder or agent")
	}
	if strings.TrimSpace(v.Text) == "" || len(v.Text) > 8192 {
		return fmt.Errorf("text must contain 1–8192 bytes")
	}
	if v.At.IsZero() {
		return fmt.Errorf("at is required")
	}
	if v.Repeat != "once" && v.Repeat != "daily" && v.Repeat != "weekly" && v.Repeat != "monthly" && v.Repeat != "yearly" {
		return fmt.Errorf("repeat must be once, daily, weekly, monthly, or yearly")
	}
	if v.Timezone == "" {
		return fmt.Errorf("IANA timezone is required")
	}
	if _, err := time.LoadLocation(v.Timezone); err != nil {
		return fmt.Errorf("invalid timezone: %w", err)
	}
	if v.Route.Platform != "telegram" || v.Route.ChatID == 0 || v.Route.UserID == 0 {
		return fmt.Errorf("invalid schedule owner")
	}
	return nil
}

func daysInMonth(loc *time.Location, year int, month time.Month) int {
	return time.Date(year, month+1, 0, 12, 0, 0, 0, loc).Day()
}

// nextOccurrence preserves local wall time, not elapsed 24-hour intervals.
// Daily/weekly advance by civil days. Monthly keeps the anchor day-of-month,
// clamping into shorter months (Jan 31 -> Feb 28/29) without drifting:
// every occurrence re-anchors to v.At, so March returns to the 31st.
// Yearly keeps the anchor month/day, clamping Feb 29 into non-leap years
// (Feb 28). Nonexistent DST wall times are skipped; an ambiguous wall time
// fires once.
func nextOccurrence(v Schedule, after time.Time) time.Time {
	if v.Repeat == "once" {
		return time.Time{}
	}
	loc, _ := time.LoadLocation(v.Timezone)
	anchor, local := v.At.In(loc), after.In(loc)
	switch v.Repeat {
	case "monthly":
		for offset := 0; offset <= 14; offset++ {
			base := time.Date(local.Year(), local.Month()+time.Month(offset), 1, 12, 0, 0, 0, loc)
			yy, mm := base.Year(), base.Month()
			day := anchor.Day()
			if dim := daysInMonth(loc, yy, mm); day > dim {
				day = dim
			}
			candidate := time.Date(yy, mm, day, anchor.Hour(), anchor.Minute(), anchor.Second(), anchor.Nanosecond(), loc)
			if candidate.Hour() != anchor.Hour() || candidate.Minute() != anchor.Minute() {
				continue
			}
			if candidate.After(after) && !candidate.Before(v.At) {
				return candidate.UTC()
			}
		}
		return time.Time{}
	case "yearly":
		for offset := 0; offset <= 5; offset++ {
			yy := local.Year() + offset
			mm := anchor.Month()
			day := anchor.Day()
			if dim := daysInMonth(loc, yy, mm); day > dim {
				day = dim
			}
			candidate := time.Date(yy, mm, day, anchor.Hour(), anchor.Minute(), anchor.Second(), anchor.Nanosecond(), loc)
			if candidate.Hour() != anchor.Hour() || candidate.Minute() != anchor.Minute() {
				continue
			}
			if candidate.After(after) && !candidate.Before(v.At) {
				return candidate.UTC()
			}
		}
		return time.Time{}
	case "daily", "weekly":
		// A weekly occurrence can fall in a DST gap. Include the following week.
		for day := 0; day <= 14; day++ {
			date := time.Date(local.Year(), local.Month(), local.Day()+day, 12, 0, 0, 0, loc)
			if v.Repeat == "weekly" && date.Weekday() != anchor.Weekday() {
				continue
			}
			candidate := time.Date(date.Year(), date.Month(), date.Day(), anchor.Hour(), anchor.Minute(), anchor.Second(), anchor.Nanosecond(), loc)
			if candidate.Hour() != anchor.Hour() || candidate.Minute() != anchor.Minute() {
				continue
			}
			if candidate.After(after) && !candidate.Before(v.At) {
				return candidate.UTC()
			}
		}
		return time.Time{}
	default:
		return time.Time{}
	}
}
