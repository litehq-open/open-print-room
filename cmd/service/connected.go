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
		printers := s.printersSnapshot()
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

// buildingLocation returns the building time zone location and its IANA
// name. Both are nil and empty when no building time zone is set; callers
// must not treat that as UTC for page counts.
func (s *Service) buildingLocation() (*time.Location, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.location, s.timeZoneName
}

// pageCountsForPeriod returns the per-person page counts for the inclusive
// local date range fromStr..toStr in the building time zone, together with
// the IANA building time zone name used. When no building time zone is set it
// returns buildingTimeZoneNotSetMessage; otherwise it returns a plain message
// when the dates are missing or invalid. Both the connected endpoint (guide
// 5.3) and the admin page (guide 6.3) call this one helper so their answers
// can never disagree.
func (s *Service) pageCountsForPeriod(fromStr, toStr string) ([]pageCountEntry, string, string) {
	s.mu.Lock()
	zoneName := s.timeZoneName
	loc := s.location
	if loc == nil || zoneName == "" {
		s.mu.Unlock()
		return nil, "", buildingTimeZoneNotSetMessage
	}
	if fromStr == "" || toStr == "" {
		s.mu.Unlock()
		return nil, zoneName, "Both from and to dates are required."
	}
	// from and to are local calendar dates in the building's time zone, both
	// inclusive. localDayStart checks each date exists in the zone, including
	// zones whose clock change falls at local midnight.
	from, err := localDayStart(fromStr, loc)
	if err != nil {
		s.mu.Unlock()
		return nil, zoneName, "The from date is not a valid date."
	}
	to, err := localDayStart(toStr, loc)
	if err != nil {
		s.mu.Unlock()
		return nil, zoneName, "The to date is not a valid date."
	}
	if from.After(to) {
		s.mu.Unlock()
		return nil, zoneName, "The from date must not be after the to date."
	}
	fromDate, err := time.Parse("2006-01-02", fromStr)
	if err != nil {
		s.mu.Unlock()
		return nil, zoneName, "The from date is not a valid date."
	}

	counts := make(map[string]*pageCountEntry)
	for _, j := range s.jobs {
		if j.State != protocol.StatePrinted || j.PrintedAt == nil {
			continue
		}
		// The local date is fixed when the job is printed (or, for a job
		// printed before any zone was set, in the first zone that is set).
		// A later zone change never moves a printed job, so use the
		// snapshotted date and only fall back to PrintedAt when it is missing.
		date := j.PrintedLocalDate
		localDay, parseErr := time.Parse("2006-01-02", date)
		if date == "" || parseErr != nil {
			date = j.PrintedAt.In(loc).Format("2006-01-02")
			localDay, _ = time.Parse("2006-01-02", date)
		}
		if date < fromStr || date > toStr {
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

		d := c.dayMap[date]
		if d == nil {
			d = newBucket()
			c.dayMap[date] = d
		}
		addToBucket(d, key, pages, 1, two, one)

		// Group by the job's fixed calendar date, not by the query's zone, so
		// its day, week and month never move after a zone change. Calendar
		// arithmetic uses UTC midnights so a zone with a clock change at local
		// midnight cannot shift a boundary.
		monthStart := time.Date(localDay.Year(), localDay.Month(), 1, 0, 0, 0, 0, time.UTC)
		monday := localDay.AddDate(0, 0, -((int(localDay.Weekday()) + 6) % 7))
		ws := monday
		if ws.Before(monthStart) {
			ws = monthStart
		}
		if ws.Before(fromDate) {
			ws = fromDate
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
	return out, zoneName, ""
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

// pageCountsResponse is the 200 body of GET /connected/v1/page-counts: the
// IANA building time zone name used for the counts next to the people list.
type pageCountsResponse struct {
	TimeZone string           `json:"time_zone"`
	People   []pageCountEntry `json:"people"`
}

func (s *Service) handlePageCounts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	out, zoneName, message := s.pageCountsForPeriod(q.Get("from"), q.Get("to"))
	if message != "" {
		status := http.StatusBadRequest
		code := protocol.CodeBadRequest
		if message == buildingTimeZoneNotSetMessage {
			status = http.StatusConflict
			code = protocol.CodeConflict
		}
		writeError(w, status, code, message)
		return
	}
	if out == nil {
		out = []pageCountEntry{}
	}
	writeJSON(w, http.StatusOK, pageCountsResponse{TimeZone: zoneName, People: out})
}
