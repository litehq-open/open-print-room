package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

const (
	maxJSONBody       = 1 << 20
	maxPDFSize        = 50 << 20
	maxFormOverhead   = 1 << 20
	passMaxAhead      = 10 * time.Minute
	cookieMember      = "opr_member"
	cookieAdmin       = "opr_admin"
	cookieAdminLogin  = "opr_admin_pending"
	loginCookieTTL    = 10 * time.Minute
	uploadNumberTTL   = 10 * time.Minute
	maxUploadRecords  = 1024

	adminMaxFailures   = 5
	adminFailureWindow = 15 * time.Minute
	defaultStuckAfter  = 30 * time.Minute
)

type memberSession struct {
	Kind     string   `json:"kind"`
	Sid      string   `json:"sid"`
	Person   string   `json:"person"`
	Printers []string `json:"printers"`
	LinkID   string   `json:"link_id,omitempty"`
	Exp      int64    `json:"exp"`
}

type uploadRecord struct {
	JobID  string    `json:"job_id"`
	Person string    `json:"person"`
	Exp    time.Time `json:"exp"`
}

type adminSession struct {
	Kind string `json:"kind"`
	Sid  string `json:"sid"`
	Exp  int64  `json:"exp"`
}

// Service is the print service: HTTPS handlers, the job queue state machine,
// storage under the data folder and the sweeper.
type Service struct {
	cfg        Config
	dataDir    string
	secret     []byte
	logger     *log.Logger
	now        func() time.Time
	sessionTTL time.Duration
	retention  time.Duration
	sweepEvery time.Duration
	stuckAfter time.Duration
	publicURL  string
	maxPDFSize int64

	// timeZoneName and location are the building time zone, protected by mu.
	timeZoneName string
	location     *time.Location

	printersByID     map[string]protocol.Printer
	printers         []protocol.Printer
	peopleSet        map[string]bool
	peopleOrder      []string
	pairings         []pairingRecord
	usedPairingCodes []usedPairingCode
	withdrawals      []printerWithdrawal
	pairedPrinters   []pairedPrinterRecord
	pairedPrinterIDs map[string]bool
	newIDSecret      func() (string, error)
	pairFailures     map[string][]time.Time

	// configCompanies holds the companies from the config file.
	// companyOverrides holds the companies changed on the admin page; an
	// empty value is an explicit override that clears the config company.
	configCompanies  map[string]string
	companyOverrides map[string]string
	printPCs         []PrintPCConfig
	connectedHash    string
	adminHash        string
	// verifyAdminPassword is verifyPassword in production; tests replace it
	// to observe or pace password checks.
	verifyAdminPassword func(hash, password string) bool

	// startedAt is when the service started.
	startedAt time.Time

	// IPP endpoint state, protected by ippMu. Lock order: ippMu before mu.
	ippMu         sync.Mutex
	ippNextJobID  int32
	ippJobIDs     map[string]int32
	ippIDToRec    map[int32]string
	ippReplays    map[string]*ippReplayRecord
	ippPending    map[int32]*ippPendingJob
	ippRate       map[string]*ippRateCounter

	mu               sync.Mutex
	jobs             map[string]*JobRecord
	links            map[string]*LinkRecord
	linksByHash      map[string]*LinkRecord
	printAddresses   map[string]*PrintAddressRecord
	addrByHash       map[string]*PrintAddressRecord
	usedJTI          map[string]int64
	uploads          map[string]uploadRecord
	adminSessions    map[string]int64
	adminFailCount   int
	adminFailStart   time.Time
	adminInFlight    int
	notify           chan struct{}
	saveJobHook       func(*JobRecord) error
	saveIPPStateHook  func() error
	saveLinksHook     func() error
	saveAddressesHook func() error
	savePairingsHook  func() error
	savePrintPCsHook  func() error

	sweepStop chan struct{}
	sweepDone chan struct{}
}

// NewService checks the settings, loads stored state, sweeps expired jobs
// once on start and returns a ready service.
func NewService(cfg Config, logger *log.Logger) (*Service, error) {
	if logger == nil {
		logger = log.Default()
	}
	if cfg.DataDir == "" {
		return nil, errors.New("data_dir is required")
	}
	sessionTTL, err := parseDurationSetting("session_lifetime", cfg.SessionLifetime, defaultSessionLifetime)
	if err != nil {
		return nil, err
	}
	retention, err := parseDurationSetting("retention", cfg.Retention, defaultRetention)
	if err != nil {
		return nil, err
	}
	sweepEvery, err := parseDurationSetting("sweep_interval", cfg.SweepInterval, defaultSweepInterval)
	if err != nil {
		return nil, err
	}
	stuckAfter := defaultStuckAfter
	if cfg.StuckAfterMinutes < 0 {
		return nil, errors.New("stuck_after_minutes must not be negative")
	}
	if cfg.StuckAfterMinutes > 0 {
		stuckAfter = time.Duration(cfg.StuckAfterMinutes) * time.Minute
	}
	if isPlaceholderValue(cfg.AdminPasswordHash) || sampleAdminHashes[cfg.AdminPasswordHash] {
		return nil, errors.New("admin_password_hash must be a freshly made hash, not a sample or placeholder; use -hash-password")
	}
	if _, _, _, err := parsePasswordHash(cfg.AdminPasswordHash); err != nil {
		return nil, err
	}
	if isPlaceholderValue(cfg.PassSecret) || samplePassSecrets[strings.ToLower(cfg.PassSecret)] {
		return nil, errors.New("pass_secret must be a fresh secret, not a sample or placeholder; use -gen-secret")
	}
	if len(cfg.PassSecret) < minPassSecretLength {
		return nil, errors.New("pass_secret must be at least 32 characters")
	}
	connectedHash := strings.ToLower(cfg.ConnectedSystemTokenSHA256)
	if connectedHash != "" {
		if isPlaceholderValue(connectedHash) || sampleTokenHashes[connectedHash] {
			return nil, errors.New("connected_system_token_sha256 must be a fresh token hash, not a sample or placeholder; use -gen-token and -hash-token")
		}
		if !isHex64(connectedHash) {
			return nil, errors.New("connected_system_token_sha256 must be a SHA-256 hex hash")
		}
	}
	seenTokenHashes := make(map[string]bool)
	if connectedHash != "" {
		seenTokenHashes[connectedHash] = true
	}

	printersByID := make(map[string]protocol.Printer)
	printers := make([]protocol.Printer, 0, len(cfg.Printers))
	for _, p := range cfg.Printers {
		if p.ID == "" || p.Name == "" {
			return nil, errors.New("every printer needs an id and a name")
		}
		if _, dup := printersByID[p.ID]; dup {
			return nil, errors.New("printer ids must be unique")
		}
		if len(p.Paper) == 0 {
			return nil, errors.New("every printer needs at least one paper size")
		}
		for _, paper := range p.Paper {
			if paper != protocol.PaperA4 && paper != protocol.PaperA3 {
				return nil, errors.New("printer paper sizes must be A4 or A3")
			}
		}
		printersByID[p.ID] = p
		printers = append(printers, p)
	}

	peopleSet := make(map[string]bool)
	peopleOrder := make([]string, 0, len(cfg.People))
	for _, person := range cfg.People {
		if person == "" || strings.ContainsAny(person, " \t\r\n/") {
			return nil, errors.New("person numbers must not be empty or contain spaces or slashes")
		}
		if peopleSet[person] {
			return nil, fmt.Errorf("person number %q is listed more than once", person)
		}
		peopleSet[person] = true
		peopleOrder = append(peopleOrder, person)
	}

	printPCs := make([]PrintPCConfig, 0, len(cfg.PrintPCs))
	seenPC := make(map[string]bool)
	for _, pc := range cfg.PrintPCs {
		if pc.ID == "" {
			return nil, errors.New("every print PC needs an id")
		}
		if seenPC[pc.ID] {
			return nil, errors.New("print PC ids must be unique")
		}
		seenPC[pc.ID] = true
		if _, ok := printersByID[pc.Printer]; !ok {
			return nil, errors.New("every print PC needs a known printer")
		}
		pc.TokenSHA256 = strings.ToLower(pc.TokenSHA256)
		if isPlaceholderValue(pc.TokenSHA256) || sampleTokenHashes[pc.TokenSHA256] {
			return nil, errors.New("every print PC needs a fresh token_sha256 hash, not a sample or placeholder; use -gen-token and -hash-token")
		}
		if !isHex64(pc.TokenSHA256) {
			return nil, errors.New("every print PC needs a token_sha256 hash")
		}
		if seenTokenHashes[pc.TokenSHA256] {
			return nil, errors.New("token hashes must be different for the connected system and every print PC")
		}
		seenTokenHashes[pc.TokenSHA256] = true
		printPCs = append(printPCs, pc)
	}

	publicURL := cfg.PublicURL
	if publicURL == "" {
		publicURL = defaultPublicURL
	}
	parsedPublicURL, err := url.Parse(publicURL)
	if err != nil || !strings.EqualFold(parsedPublicURL.Scheme, "https") || parsedPublicURL.Hostname() == "" {
		return nil, errors.New("public_url must be an https URL with a host, for example https://prints.example")
	}
	if strings.TrimRight(parsedPublicURL.Path, "/") != "" {
		return nil, errors.New("public_url must not contain a path; use only the scheme and host, for example https://prints.example")
	}
	if parsedPublicURL.User != nil || parsedPublicURL.RawQuery != "" || parsedPublicURL.Fragment != "" {
		return nil, errors.New("public_url must use only the scheme and host, for example https://prints.example")
	}
	publicURL = strings.TrimRight(publicURL, "/")

	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "jobs"), 0o700); err != nil {
		return nil, errors.New("the data folder could not be created")
	}
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "files"), 0o700); err != nil {
		return nil, errors.New("the data folder could not be created")
	}
	secret, err := loadOrCreateSecret(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	storedSettings, err := loadSettings(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	configCompanies := make(map[string]string)
	for person, company := range cfg.Companies {
		if !peopleSet[person] || !validCompany(company) {
			return nil, errors.New("company settings are not valid")
		}
		configCompanies[person] = company
	}
	// Admin changes live in settings.json. Entries written by older versions
	// copied every config company into the file; they are read as overrides
	// as before. A removed person may still have an entry there: ignore it on
	// load so historical job snapshots remain available and the current
	// people list can still be served.
	companyOverrides := make(map[string]string)
	for person, company := range storedSettings.Companies {
		if !peopleSet[person] {
			continue
		}
		if !validCompany(company) {
			return nil, errors.New("company settings are not valid")
		}
		companyOverrides[person] = company
	}
	zoneName := cfg.BuildingTimeZone
	if storedSettings.BuildingTimeZone != "" {
		zoneName = storedSettings.BuildingTimeZone
	}
	// The building time zone has no default. An empty value means it has not
	// been set yet: the service starts and runs as usual, but produces no page
	// counts until an admin sets the zone. A value that is present must be a
	// known IANA name.
	var location *time.Location
	if strings.TrimSpace(zoneName) != "" {
		location, zoneName, err = validateTimeZoneName(zoneName)
		if err != nil {
			return nil, errors.New("building_time_zone is not a known time zone")
		}
	} else {
		zoneName = ""
	}

	s := &Service{
		cfg:                 cfg,
		dataDir:             cfg.DataDir,
		secret:              secret,
		logger:              logger,
		now:                 time.Now,
		sessionTTL:          sessionTTL,
		retention:           retention,
		sweepEvery:          sweepEvery,
		stuckAfter:          stuckAfter,
		publicURL:           publicURL,
		maxPDFSize:          maxPDFSize,
		timeZoneName:        zoneName,
		location:            location,
		printersByID:        printersByID,
		printers:            printers,
		peopleSet:           peopleSet,
		peopleOrder:         peopleOrder,
		configCompanies:     configCompanies,
		companyOverrides:    companyOverrides,
		printPCs:            printPCs,
		pairedPrinterIDs:    make(map[string]bool),
		newIDSecret:         randomPairSecret,
		pairFailures:        make(map[string][]time.Time),
		connectedHash:       connectedHash,
		adminHash:           cfg.AdminPasswordHash,
		verifyAdminPassword: verifyPassword,
		ippNextJobID:        1,
		ippJobIDs:           make(map[string]int32),
		ippIDToRec:          make(map[int32]string),
		ippReplays:          make(map[string]*ippReplayRecord),
		ippPending:          make(map[int32]*ippPendingJob),
		ippRate:             make(map[string]*ippRateCounter),
		jobs:                make(map[string]*JobRecord),
		links:               make(map[string]*LinkRecord),
		linksByHash:         make(map[string]*LinkRecord),
		printAddresses:      make(map[string]*PrintAddressRecord),
		addrByHash:          make(map[string]*PrintAddressRecord),
		usedJTI:             make(map[string]int64),
		uploads:             make(map[string]uploadRecord),
		adminSessions:       make(map[string]int64),
		notify:              make(chan struct{}),
	}
	if err := s.loadJobs(); err != nil {
		return nil, errors.New("stored jobs could not be read")
	}
	if location != nil {
		s.fixPrintedLocalDatesLocked(location)
	}
	if err := s.loadLinks(); err != nil {
		return nil, errors.New("stored links could not be read")
	}
	if err := s.loadPrintAddresses(); err != nil {
		return nil, errors.New("stored printer addresses could not be read")
	}
	if err := s.loadPairings(); err != nil {
		return nil, errors.New("stored pairing records could not be read")
	}
	if err := s.loadUsedJTI(); err != nil {
		return nil, errors.New("stored used passes could not be read")
	}
	if err := s.loadUploads(); err != nil {
		return nil, errors.New("stored upload records could not be read")
	}
	s.startedAt = s.now()
	if err := s.loadIPPState(); err != nil {
		return nil, errors.New("stored IPP state could not be read")
	}
	s.mu.Lock()
	s.sweepLocked(s.now())
	s.mu.Unlock()
	return s, nil
}

// companyFor returns the effective company for person: an admin override
// wins over the company from the config file, including an explicit empty
// override. The caller must hold s.mu.
func (s *Service) companyFor(person string) string {
	if company, ok := s.companyOverrides[person]; ok {
		return company
	}
	return s.configCompanies[person]
}

// StartSweeper starts the timer that expires old jobs and deletes their files.
func (s *Service) StartSweeper() {
	s.mu.Lock()
	if s.sweepStop != nil {
		s.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	s.sweepStop = stop
	s.sweepDone = done
	interval := s.sweepEvery
	s.mu.Unlock()
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				s.Sweep()
			}
		}
	}()
}

// Close stops the sweeper timer if it is running.
func (s *Service) Close() {
	s.mu.Lock()
	stop := s.sweepStop
	done := s.sweepDone
	s.sweepStop = nil
	s.sweepDone = nil
	s.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
}

// Sweep expires jobs whose time has run out, deletes files of terminal jobs
// and drops used pass ids whose expiry has passed.
func (s *Service) Sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(s.now())
}

func (s *Service) sweepLocked(now time.Time) {
	expiredNow := 0
	for _, j := range s.jobs {
		removed := false
		for _, event := range s.withdrawals {
			if event.Printer == j.Printer && !j.CreatedAt.After(event.At) {
				removed = true
				break
			}
		}
		if removed && !j.Reported && (j.State == protocol.StateQueued || j.State == protocol.StateOffered || j.State == protocol.StatePrinting || j.State == protocol.StateUnknown) {
			updated := *j
			updated.State = protocol.StateFailed
			updated.Detail = "printer removed"
			oldFile := updated.FileID
			updated.FileID = ""
			if err := s.saveJobLocked(&updated); err != nil {
				// The withdrawal is already durable. Keep the job out of the
				// queue and leave the blob id for the next sweep to retry.
				j.State = protocol.StateFailed
				j.Detail = "printer removed"
				s.logger.Printf("a job record could not be saved")
				continue
			}
			*j = updated
			s.removeBlobLocked(oldFile)
			continue
		}
		updated := *j
		changed := false
		expired := false
		switch updated.State {
		case protocol.StateQueued, protocol.StateOffered, protocol.StatePrinting, protocol.StateUnknown:
			if !now.Before(updated.ExpiresAt) {
				updated.State = protocol.StateExpired
				changed = true
				expired = true
			} else if (updated.State == protocol.StatePrinting || updated.State == protocol.StateOffered) &&
				!updated.Reported && s.stuckAfter > 0 {
				start := updated.CreatedAt
				if updated.OfferedAt != nil {
					start = *updated.OfferedAt
				}
				if !now.Before(start.Add(s.stuckAfter)) {
					updated.State = protocol.StateUnknown
					changed = true
				}
			}
		}
		deleteFileID := ""
		if updated.State == protocol.StateExpired || updated.State == protocol.StatePrinted || updated.State == protocol.StateFailed {
			if updated.FileID != "" {
				deleteFileID = updated.FileID
				updated.FileID = ""
				changed = true
			}
		}
		if changed {
			if err := s.saveJobLocked(&updated); err != nil {
				s.logger.Printf("a job record could not be saved")
				continue
			}
			*j = updated
			if deleteFileID != "" {
				s.removeBlobLocked(deleteFileID)
			}
			if expired {
				expiredNow++
			}
		}
	}

	referenced := make(map[string]bool)
	for _, j := range s.jobs {
		// Keep a blob while any job record still points at it, including a
		// terminal record whose updated save has not succeeded yet.
		if j.FileID != "" {
			referenced[j.FileID+".pdf"] = true
		}
	}
	if entries, err := os.ReadDir(filepath.Join(s.dataDir, "files")); err == nil {
		for _, e := range entries {
			if e.IsDir() || referenced[e.Name()] {
				continue
			}
			_ = os.Remove(filepath.Join(s.dataDir, "files", e.Name()))
		}
	}

	jtiChanged := false
	for jti, exp := range s.usedJTI {
		if exp <= now.Unix() {
			delete(s.usedJTI, jti)
			jtiChanged = true
		}
	}
	if jtiChanged {
		if err := s.saveUsedJTILocked(); err != nil {
			s.logger.Printf("used passes could not be saved")
		}
	}
	for sid, exp := range s.adminSessions {
		if exp <= now.Unix() {
			delete(s.adminSessions, sid)
		}
	}
	if s.trimUploadsLocked(now, maxUploadRecords) {
		if err := s.saveUploadsLocked(); err != nil {
			// The jobs themselves are stored separately, so only the
			// one-time upload numbers (the dedupe records) are lost; a
			// replay of a form could make a second job.
			s.logger.Printf("upload records could not be saved")
		}
	}
	if s.adminFailCount > 0 && now.Sub(s.adminFailStart) >= adminFailureWindow {
		s.adminFailCount = 0
		s.adminFailStart = time.Time{}
	}
	if expiredNow > 0 {
		s.logger.Printf("sweeper expired %d jobs", expiredNow)
	}
}

func (s *Service) saveJobLocked(j *JobRecord) error {
	if s.saveJobHook != nil {
		if err := s.saveJobHook(j); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(s.jobPath(j.ID), data)
}

// fixPrintedLocalDatesLocked gives every printed job that has no local date
// the local date of its PrintedAt in loc and saves the record. It runs when
// the first building time zone is set and on start when a zone is already
// set, so jobs printed before any zone was set are fixed once and never move
// after a later zone change.
func (s *Service) fixPrintedLocalDatesLocked(loc *time.Location) {
	for _, j := range s.jobs {
		if j.State != protocol.StatePrinted || j.PrintedAt == nil || j.PrintedLocalDate != "" {
			continue
		}
		j.PrintedLocalDate = j.PrintedAt.In(loc).Format("2006-01-02")
		if err := s.saveJobLocked(j); err != nil {
			s.logger.Printf("a job record could not be saved")
		}
	}
}

func (s *Service) saveLinksLocked() error {
	if s.saveLinksHook != nil {
		if err := s.saveLinksHook(); err != nil {
			return err
		}
	}
	list := make([]*LinkRecord, 0, len(s.links))
	for _, l := range s.links {
		list = append(list, l)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(s.dataDir, "links.json"), data)
}

func (s *Service) saveUsedJTILocked() error {
	data, err := json.MarshalIndent(s.usedJTI, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(s.dataDir, "used_jti.json"), data)
}

func (s *Service) saveUploadsLocked() error {
	data, err := json.MarshalIndent(s.uploads, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(s.dataDir, "uploads.json"), data)
}

// trimUploadsLocked drops expired upload records and keeps at most limit of
// the newest ones. It reports whether anything was removed.
func (s *Service) trimUploadsLocked(now time.Time, limit int) bool {
	changed := false
	for key, rec := range s.uploads {
		if !now.Before(rec.Exp) {
			delete(s.uploads, key)
			changed = true
		}
	}
	for len(s.uploads) > limit {
		var oldestKey string
		var oldestExp time.Time
		first := true
		for key, rec := range s.uploads {
			if first || rec.Exp.Before(oldestExp) ||
				(rec.Exp.Equal(oldestExp) && key < oldestKey) {
				oldestKey, oldestExp, first = key, rec.Exp, false
			}
		}
		if oldestKey == "" {
			break
		}
		delete(s.uploads, oldestKey)
		changed = true
	}
	return changed
}

func (s *Service) signalLocked() {
	close(s.notify)
	s.notify = make(chan struct{})
}

func (s *Service) generateJobIDLocked() (string, error) {
	for i := 0; i < 8; i++ {
		part, err := randomHex(12)
		if err != nil {
			return "", err
		}
		id := "job-" + part
		if _, exists := s.jobs[id]; !exists {
			return id, nil
		}
	}
	return "", errors.New("could not make a job id")
}

func loadOrCreateSecret(dataDir string) ([]byte, error) {
	path := filepath.Join(dataDir, "secret.key")
	data, err := os.ReadFile(path)
	if err == nil {
		if len(data) < 32 {
			return nil, errors.New("the session key is too short")
		}
		return data, nil
	}
	if !os.IsNotExist(err) {
		return nil, errors.New("the session key could not be read")
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, errors.New("the session key could not be made")
	}
	if err := atomicWriteFile(path, key); err != nil {
		return nil, errors.New("the session key could not be saved")
	}
	return key, nil
}

func (s *Service) signRaw(purpose string, payload []byte) []byte {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(purpose))
	mac.Write([]byte{0})
	mac.Write(payload)
	return mac.Sum(nil)
}

func (s *Service) signValue(purpose string, v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	sig := base64.RawURLEncoding.EncodeToString(s.signRaw(purpose, []byte(payload)))
	return payload + "." + sig, nil
}

func (s *Service) verifyValue(purpose, value string, v any) bool {
	parts := strings.Split(value, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	if subtle.ConstantTimeCompare(sig, s.signRaw(purpose, []byte(parts[0]))) != 1 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(v) == nil
}

func (s *Service) newMemberSession(person string, printers []string, linkID string) (string, error) {
	sid, err := randomHex(16)
	if err != nil {
		return "", err
	}
	ms := memberSession{
		Kind:     "member",
		Sid:      sid,
		Person:   person,
		Printers: append([]string(nil), printers...),
		LinkID:   linkID,
		Exp:      s.now().Add(s.sessionTTL).Unix(),
	}
	return s.signValue("member", ms)
}

// printersSnapshotLocked returns a copy of the printer list. The caller holds
// s.mu.
func (s *Service) printersSnapshotLocked() []protocol.Printer {
	out := make([]protocol.Printer, len(s.printers))
	for i, p := range s.printers {
		cp := p
		cp.Paper = append([]string(nil), p.Paper...)
		out[i] = cp
	}
	return out
}

// printersSnapshot returns a copy of the printer list taken under s.mu.
func (s *Service) printersSnapshot() []protocol.Printer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.printersSnapshotLocked()
}

// printerIn finds a printer by id in a snapshot.
func printerIn(printers []protocol.Printer, id string) (protocol.Printer, bool) {
	for _, p := range printers {
		if p.ID == id {
			return p, true
		}
	}
	return protocol.Printer{}, false
}

// memberSessionAllowed checks that the person, the personal link (if the
// session came from one) and every printer in the session are still allowed.
func (s *Service) memberSessionAllowed(ms memberSession) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.peopleSet[ms.Person] {
		return false
	}
	if ms.LinkID != "" {
		link := s.links[ms.LinkID]
		if link == nil || link.Withdrawn || link.Person != ms.Person {
			return false
		}
		for _, id := range ms.Printers {
			if !containsString(link.Printers, id) {
				return false
			}
		}
	}
	printers := s.printersSnapshotLocked()
	for _, id := range ms.Printers {
		if _, ok := printerIn(printers, id); !ok {
			return false
		}
	}
	return true
}

func (s *Service) readMemberSession(w http.ResponseWriter, r *http.Request) (memberSession, bool) {
	var ms memberSession
	c, err := r.Cookie(cookieMember)
	if err != nil || c.Value == "" {
		return ms, false
	}
	if !s.verifyValue("member", c.Value, &ms) {
		clearCookie(w, cookieMember, s.now())
		return ms, false
	}
	if ms.Kind != "member" || ms.Person == "" || len(ms.Printers) == 0 || ms.Exp <= s.now().Unix() {
		clearCookie(w, cookieMember, s.now())
		return ms, false
	}
	if !s.memberSessionAllowed(ms) {
		clearCookie(w, cookieMember, s.now())
		return memberSession{}, false
	}
	return ms, true
}

func (s *Service) newAdminSession() (adminSession, string, error) {
	sid, err := randomHex(16)
	if err != nil {
		return adminSession{}, "", err
	}
	exp := s.now().Add(s.sessionTTL).Unix()
	as := adminSession{Kind: "admin", Sid: sid, Exp: exp}
	value, err := s.signValue("admin", as)
	if err != nil {
		return adminSession{}, "", err
	}
	s.mu.Lock()
	s.adminSessions[sid] = exp
	s.mu.Unlock()
	return as, value, nil
}

func (s *Service) readAdminSession(r *http.Request) (adminSession, bool) {
	var as adminSession
	c, err := r.Cookie(cookieAdmin)
	if err != nil || c.Value == "" {
		return as, false
	}
	if !s.verifyValue("admin", c.Value, &as) {
		return as, false
	}
	if as.Kind != "admin" || as.Sid == "" || as.Exp <= s.now().Unix() {
		return as, false
	}
	s.mu.Lock()
	exp, ok := s.adminSessions[as.Sid]
	s.mu.Unlock()
	if !ok || exp <= s.now().Unix() {
		return as, false
	}
	return as, true
}

func (s *Service) csrfForSession(sid string) string {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte("csrf\x00"))
	mac.Write([]byte(sid))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Service) loginCSRF(nonce string) string {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte("login\x00"))
	mac.Write([]byte(nonce))
	return hex.EncodeToString(mac.Sum(nil))
}

func constantTimeEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func setSessionCookie(w http.ResponseWriter, name, value string, ttl time.Duration, now time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		Expires:  now.Add(ttl),
		MaxAge:   int(ttl.Seconds()),
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
}

func clearCookie(w http.ResponseWriter, name string, now time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		Expires:  now.Add(-time.Hour),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
}
