package main

import (
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

func (s *Service) authenticateConnected(r *http.Request) bool {
	if s.connectedHash == "" {
		return false
	}
	token := bearerToken(r)
	if token == "" {
		return false
	}
	return protocol.TokensEqual(protocol.HashToken(token), s.connectedHash)
}

func (s *Service) handleConnected(w http.ResponseWriter, r *http.Request) {
	if !s.authenticateConnected(r) {
		writeError(w, http.StatusUnauthorized, protocol.CodeUnauthorized, "Missing or wrong bearer token.")
		return
	}
	switch r.URL.Path {
	case "/connected/v1/people":
		if r.Method != http.MethodGet {
			writeMethodNotAllowedAPI(w)
			return
		}
		people := make([]protocol.Person, 0, len(s.peopleOrder))
		for _, person := range s.peopleOrder {
			people = append(people, protocol.Person{Person: person})
		}
		writeJSON(w, http.StatusOK, people)
	case "/connected/v1/printers":
		if r.Method != http.MethodGet {
			writeMethodNotAllowedAPI(w)
			return
		}
		printers := make([]protocol.Printer, 0, len(s.printers))
		for _, p := range s.printers {
			cp := p
			cp.Paper = append([]string(nil), p.Paper...)
			printers = append(printers, cp)
		}
		writeJSON(w, http.StatusOK, printers)
	case "/connected/v1/page-counts":
		if r.Method != http.MethodGet {
			writeMethodNotAllowedAPI(w)
			return
		}
		s.handlePageCounts(w, r)
	default:
		writeError(w, http.StatusNotFound, protocol.CodeNotFound, "Unknown path.")
	}
}

type pageSplitEntry struct {
	Color bool   `json:"color"`
	Paper string `json:"paper"`
	Pages int    `json:"pages"`
	Jobs  int    `json:"jobs"`
}

type pageCountEntry struct {
	Person string           `json:"person"`
	Pages  int              `json:"pages"`
	Jobs   int              `json:"jobs"`
	Split  []pageSplitEntry `json:"split"`

	splitTotals map[splitKey]*splitTotal
}

type splitKey struct {
	color bool
	paper string
}

type splitTotal struct {
	pages int
	jobs  int
}

func paperOrder(paper string) int {
	switch paper {
	case protocol.PaperA4:
		return 0
	case protocol.PaperA3:
		return 1
	}
	return 2
}

// localDayStart returns the first instant whose local date in loc is dateStr.
// For a zone whose clock change falls at local midnight (for example
// America/Santiago) a parsed midnight can resolve to the previous day, such
// as 23:00 the day before. When the local date does not match the input date
// the result is walked forward in small steps, bounded to two hours, until
// the first instant of that date is reached.
func localDayStart(dateStr string, loc *time.Location) (time.Time, error) {
	t, err := time.ParseInLocation("2006-01-02", dateStr, loc)
	if err != nil {
		return time.Time{}, err
	}
	const step = time.Minute
	const maxSteps = 120
	for i := 0; i < maxSteps && t.Format("2006-01-02") != dateStr; i++ {
		t = t.Add(step)
	}
	if t.Format("2006-01-02") != dateStr {
		return time.Time{}, errors.New("the local date could not be found")
	}
	return t, nil
}

func (s *Service) buildingLocation() *time.Location {
	s.mu.Lock()
	loc := s.location
	s.mu.Unlock()
	if loc == nil {
		return time.UTC
	}
	return loc
}

// pageCountsForPeriod returns the per-person page counts for the inclusive
// local date range fromStr..toStr in the building time zone loc. It returns a
// plain message when the dates are missing or invalid. Both the connected
// endpoint (guide 5.3) and the admin page (guide 6.3) call this one helper so
// their numbers can never disagree.
func (s *Service) pageCountsForPeriod(fromStr, toStr string, loc *time.Location) ([]pageCountEntry, string) {
	if fromStr == "" || toStr == "" {
		return nil, "Both from and to dates are required."
	}
	if loc == nil {
		loc = time.UTC
	}
	// from and to are local calendar dates in the building's time zone, both
	// inclusive. The end of the period is the first instant of the next local
	// date, exclusive.
	from, err := localDayStart(fromStr, loc)
	if err != nil {
		return nil, "The from date is not a valid date."
	}
	to, err := localDayStart(toStr, loc)
	if err != nil {
		return nil, "The to date is not a valid date."
	}
	if from.After(to) {
		return nil, "The from date must not be after the to date."
	}
	// toExclusive is the first instant of the local date after to. The next
	// date is computed from the date string itself, not from to, because a
	// nonexistent next local midnight can normalize back to the same date.
	toDate, err := time.Parse("2006-01-02", toStr)
	if err != nil {
		return nil, "The to date is not a valid date."
	}
	nextDate := toDate.AddDate(0, 0, 1).Format("2006-01-02")
	toExclusive, err := localDayStart(nextDate, loc)
	if err != nil {
		return nil, "The to date is not a valid date."
	}

	counts := make(map[string]*pageCountEntry)
	s.mu.Lock()
	for _, j := range s.jobs {
		if j.State != protocol.StatePrinted || j.PrintedAt == nil {
			continue
		}
		local := j.PrintedAt.In(loc)
		if local.Before(from) || !local.Before(toExclusive) {
			continue
		}
		pages := j.Pages * j.Options.Copies
		c := counts[j.Person]
		if c == nil {
			c = &pageCountEntry{Person: j.Person, splitTotals: make(map[splitKey]*splitTotal)}
			counts[j.Person] = c
		}
		c.Pages += pages
		c.Jobs++
		key := splitKey{color: j.Options.Color, paper: j.Options.Paper}
		total := c.splitTotals[key]
		if total == nil {
			total = &splitTotal{}
			c.splitTotals[key] = total
		}
		total.pages += pages
		total.jobs++
	}
	s.mu.Unlock()

	out := make([]pageCountEntry, 0, len(counts))
	for _, c := range counts {
		split := make([]pageSplitEntry, 0, len(c.splitTotals))
		for key, total := range c.splitTotals {
			if total.pages <= 0 {
				continue
			}
			split = append(split, pageSplitEntry{
				Color: key.color,
				Paper: key.paper,
				Pages: total.pages,
				Jobs:  total.jobs,
			})
		}
		sort.Slice(split, func(i, j int) bool {
			if split[i].Color != split[j].Color {
				return split[i].Color
			}
			return paperOrder(split[i].Paper) < paperOrder(split[j].Paper)
		})
		c.Split = split
		c.splitTotals = nil
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Person < out[j].Person })
	return out, ""
}

func (s *Service) handlePageCounts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	out, message := s.pageCountsForPeriod(q.Get("from"), q.Get("to"), s.buildingLocation())
	if message != "" {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, message)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
