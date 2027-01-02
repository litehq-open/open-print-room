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
		s.mu.Lock()
		people := make([]protocol.Person, 0, len(s.peopleOrder))
		for _, person := range s.peopleOrder {
			people = append(people, protocol.Person{
				Person:  person,
				Company: s.companyFor(person),
			})
		}
		s.mu.Unlock()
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
	Company        string `json:"company"`
	Printer        string `json:"printer"`
	Paper          string `json:"paper"`
	Color          bool   `json:"color"`
	Sides          string `json:"sides"`
	Pages          int    `json:"pages"`
	Jobs           int    `json:"jobs"`
	TwoSidedSheets int    `json:"two_sided_sheets"`
	OneSidedSheets int    `json:"one_sided_sheets"`
}

type countBucket struct {
	Pages          int              `json:"pages"`
	Jobs           int              `json:"jobs"`
	TwoSidedSheets int              `json:"two_sided_sheets"`
	OneSidedSheets int              `json:"one_sided_sheets"`
	Split          []pageSplitEntry `json:"split"`

	splitMap map[countKey]*pageSplitEntry
}

type pageCountEntry struct {
	Person         string           `json:"person"`
	Pages          int              `json:"pages"`
	Jobs           int              `json:"jobs"`
	TwoSidedSheets int              `json:"two_sided_sheets"`
	OneSidedSheets int              `json:"one_sided_sheets"`
	Split          []pageSplitEntry `json:"split"`
	Days           []dayCount       `json:"days"`
	Weeks          []weekCount      `json:"weeks"`

	splitMap map[countKey]*pageSplitEntry
	dayMap   map[string]*countBucket
	weekMap  map[string]*countBucket
}

type dayCount struct {
	Date string `json:"date"`
	countBucket
}

type weekCount struct {
	WeekStart string `json:"week_start"`
	WeekEnd   string `json:"week_end"`
	countBucket
}

type countKey struct {
	company string
	printer string
	paper   string
	color   bool
	sides   string
}

// addSheets returns the two-sided and one-sided sheet counts for pages on
// each copy. A two-sided job puts two pages on each two-sided sheet and
// leaves an odd last page on a one-sided sheet. A one-sided job uses one
// one-sided sheet per page.
func addSheets(pages, copies int, duplex bool) (two, one int) {
	if duplex {
		return pages / 2 * copies, pages % 2 * copies
	}
	return 0, pages * copies
}

func addToBucket(b *countBucket, key countKey, pages, jobs, two, one int) {
	b.Pages += pages
	b.Jobs += jobs
	b.TwoSidedSheets += two
	b.OneSidedSheets += one
	entry := b.splitMap[key]
	if entry == nil {
		entry = &pageSplitEntry{
			Company: key.company,
			Printer: key.printer,
			Paper:   key.paper,
			Color:   key.color,
			Sides:   key.sides,
		}
		b.splitMap[key] = entry
	}
	entry.Pages += pages
	entry.Jobs += jobs
	entry.TwoSidedSheets += two
	entry.OneSidedSheets += one
}

func newBucket() *countBucket {
	return &countBucket{splitMap: make(map[countKey]*pageSplitEntry)}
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
		c := counts[j.Person]
		if c == nil {
			c = &pageCountEntry{
				Person:   j.Person,
				splitMap: make(map[countKey]*pageSplitEntry),
				dayMap:   make(map[string]*countBucket),
				weekMap:  make(map[string]*countBucket),
			}
			counts[j.Person] = c
		}
		pages := j.Pages * j.Options.Copies
		two, one := addSheets(j.Pages, j.Options.Copies, j.Options.Duplex)
		sides := "one-sided"
		if j.Options.Duplex {
			sides = "two-sided"
		}
		key := countKey{
			company: j.Company,
			printer: j.Printer,
			paper:   j.Options.Paper,
			color:   j.Options.Color,
			sides:   sides,
		}
		c.Pages += pages
		c.Jobs++
		c.TwoSidedSheets += two
		c.OneSidedSheets += one
		entry := c.splitMap[key]
		if entry == nil {
			entry = &pageSplitEntry{
				Company: key.company,
				Printer: key.printer,
				Paper:   key.paper,
				Color:   key.color,
				Sides:   key.sides,
			}
			c.splitMap[key] = entry
		}
		entry.Pages += pages
		entry.Jobs++
		entry.TwoSidedSheets += two
		entry.OneSidedSheets += one

		date := local.Format("2006-01-02")
		d := c.dayMap[date]
		if d == nil {
			d = newBucket()
			c.dayMap[date] = d
		}
		addToBucket(d, key, pages, 1, two, one)

		monthStart := time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, loc)
		monthEnd := monthStart.AddDate(0, 1, -1)
		monday := local.AddDate(0, 0, -((int(local.Weekday()) + 6) % 7))
		ws := monday
		if ws.Before(monthStart) {
			ws = monthStart
		}
		if ws.Before(from) {
			ws = from
		}
		we := monday.AddDate(0, 0, 6)
		if we.After(monthEnd) {
			we = monthEnd
		}
		if we.After(to) {
			we = to
		}
		wk := c.weekMap[ws.Format("2006-01-02")]
		if wk == nil {
			wk = newBucket()
			c.weekMap[ws.Format("2006-01-02")] = wk
		}
		addToBucket(wk, key, pages, 1, two, one)
	}
	s.mu.Unlock()

	out := make([]pageCountEntry, 0, len(counts))
	for _, c := range counts {
		c.Split = sortedSplit(c.splitMap)
		c.splitMap = nil
		for _, d := range sortedDates(c.dayMap) {
			b := c.dayMap[d]
			b.Split = sortedSplit(b.splitMap)
			c.Days = append(c.Days, dayCount{Date: d, countBucket: *b})
		}
		for _, start := range sortedDates(c.weekMap) {
			b := c.weekMap[start]
			b.Split = sortedSplit(b.splitMap)
			st, _ := time.Parse("2006-01-02", start)
			monday := st.AddDate(0, 0, -((int(st.Weekday()) + 6) % 7))
			end := monday.AddDate(0, 0, 6)
			monthEnd := time.Date(st.Year(), st.Month()+1, 0, 0, 0, 0, 0, time.UTC)
			if end.After(monthEnd) {
				end = monthEnd
			}
			rangeEnd, _ := time.Parse("2006-01-02", toStr)
			if end.After(rangeEnd) {
				end = rangeEnd
			}
			c.Weeks = append(c.Weeks, weekCount{
				WeekStart:   start,
				WeekEnd:     end.Format("2006-01-02"),
				countBucket: *b,
			})
		}
		c.dayMap = nil
		c.weekMap = nil
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Person < out[j].Person })
	return out, ""
}

func sortedDates[V any](m map[string]*V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedSplit(m map[countKey]*pageSplitEntry) []pageSplitEntry {
	out := make([]pageSplitEntry, 0, len(m))
	for _, v := range m {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Company != b.Company {
			return a.Company < b.Company
		}
		if a.Printer != b.Printer {
			return a.Printer < b.Printer
		}
		if a.Paper != b.Paper {
			return paperOrder(a.Paper) < paperOrder(b.Paper)
		}
		if a.Color != b.Color {
			return a.Color
		}
		return a.Sides < b.Sides
	})
	return out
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

func (s *Service) handlePageCounts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	out, message := s.pageCountsForPeriod(q.Get("from"), q.Get("to"), s.buildingLocation())
	if message != "" {
		writeError(w, http.StatusBadRequest, protocol.CodeBadRequest, message)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
