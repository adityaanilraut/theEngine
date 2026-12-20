package automation

import (
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

type Schedule struct {
	ID        string    `json:"id"`
	Cron      string    `json:"cron"`
	Prompt    string    `json:"prompt"`
	Recurring bool      `json:"recurring"`
	Next      time.Time `json:"next"`
	Created   time.Time `json:"created"`
}

type Schedules []Schedule

func next(expr string, now time.Time) (time.Time, error) {
	if len(strings.Fields(expr)) != 5 {
		return time.Time{}, errors.New("expected five cron fields in local time")
	}
	rule, err := cron.ParseStandard(expr)
	if err != nil {
		return time.Time{}, err
	}
	when := rule.Next(now.In(time.Local))
	if when.IsZero() {
		return when, errors.New("no matching date in the next five years")
	}
	return when, nil
}

func (s *Schedules) Add(expr, prompt string, recur bool, now time.Time) (Schedule, error) {
	if len(*s) >= 50 {
		return Schedule{}, errors.New("maximum of 50 schedules per session")
	}
	if strings.TrimSpace(prompt) == "" || len(prompt) > 8192 {
		return Schedule{}, errors.New("provide a prompt of 1–8192 bytes")
	}
	when, err := next(expr, now)
	if err != nil {
		return Schedule{}, err
	}
	item := Schedule{ID: rand.Text()[:10], Cron: expr, Prompt: prompt, Recurring: recur, Next: when, Created: now}
	*s = append(*s, item)
	return item, nil
}

func (s *Schedules) Delete(id string) error {
	for i, item := range *s {
		if item.ID == id {
			*s = slices.Delete(*s, i, i+1)
			return nil
		}
	}
	return fmt.Errorf("unknown schedule %q", id)
}

func (s Schedules) Earliest() (Schedule, bool) {
	if len(s) == 0 {
		return Schedule{}, false
	}
	return slices.MinFunc(s, func(a, b Schedule) int { return a.Next.Compare(b.Next) }), true
}

// Pop advances from now, coalescing missed intervals into one firing.
func (s *Schedules) Pop(now time.Time) (Schedule, bool, error) {
	item, ok := s.Earliest()
	if !ok || item.Next.After(now) {
		return Schedule{}, false, nil
	}
	if item.Recurring && !now.Before(item.Created.Add(7*24*time.Hour)) {
		return Schedule{}, true, s.Delete(item.ID)
	}
	if !item.Recurring {
		return item, true, s.Delete(item.ID)
	}
	when, err := next(item.Cron, now)
	if err != nil {
		return Schedule{}, false, err
	}
	for i := range *s {
		if (*s)[i].ID == item.ID {
			(*s)[i].Next = when
			break
		}
	}
	return item, true, nil
}
