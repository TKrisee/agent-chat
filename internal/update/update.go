// Package update tells the operator when a newer release of Agent Chat is
// published. It only reads the public release list: it never downloads or
// installs anything.
package update

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// LatestRelease is the GitHub endpoint for the newest published, non-draft,
// non-prerelease release of this app.
const LatestRelease = "https://api.github.com/repos/TKrisee/agent-chat/releases/latest"
const releaseTagURL = "https://github.com/TKrisee/agent-chat/releases/tag/"

const (
	firstDelay = time.Minute
	interval   = 12 * time.Hour
	maxBody    = 1 << 20
	maxNotes   = 20 << 10
)

// Status is what the About section shows.
type Status struct {
	// State is off, unchecked, checking, current, available, development or failed.
	State       string `json:"state"`
	Current     string `json:"current"`
	Latest      string `json:"latest,omitempty"`
	URL         string `json:"url,omitempty"`
	Notes       string `json:"notes,omitempty"`
	PublishedAt string `json:"publishedAt,omitempty"`
	CheckedAt   string `json:"checkedAt,omitempty"`
	Problem     string `json:"problem,omitempty"`
}

// Checker keeps the latest known release.
type Checker struct {
	Current  string
	Endpoint string
	Client   *http.Client
	// Enabled reports the operator's "Check for updates" setting.
	Enabled func(context.Context) bool
	Now     func() time.Time

	mu             sync.Mutex
	status         Status
	checking       chan struct{}
	manual         bool
	checkingManual bool
}

// New returns a checker for the running version (empty for a development build).
func New(current string, enabled func(context.Context) bool) *Checker {
	client := &http.Client{
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &Checker{Current: current, Endpoint: LatestRelease, Client: client, Enabled: enabled, Now: time.Now}
}

// Status returns the last result without contacting GitHub.
func (c *Checker) Status(ctx context.Context) Status {
	c.mu.Lock()
	status := c.status
	checking := c.checking != nil
	manual := c.manual
	if checking {
		manual = c.checkingManual
	}
	c.mu.Unlock()
	if status.State == "" {
		status.State = "unchecked"
	}
	status.Current = c.Current
	if c.Enabled != nil && !c.Enabled(ctx) && !manual {
		return Status{State: "off", Current: c.Current}
	}
	if checking {
		status.State = "checking"
	}
	return status
}

// Run checks shortly after start and then twice a day while the setting is on.
func (c *Checker) Run(ctx context.Context) {
	timer := time.NewTimer(firstDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if c.Enabled == nil || c.Enabled(ctx) {
			c.check(ctx, false)
		}
		timer.Reset(interval)
	}
}

// Check asks GitHub for the newest release now. Concurrent calls share one request.
func (c *Checker) Check(ctx context.Context) Status {
	return c.check(ctx, true)
}

func (c *Checker) check(ctx context.Context, manual bool) Status {
	c.mu.Lock()
	if wait := c.checking; wait != nil {
		c.checkingManual = c.checkingManual || manual
		c.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
		}
		return c.Status(ctx)
	}
	done := make(chan struct{})
	c.checking, c.checkingManual = done, manual
	c.mu.Unlock()

	status := c.fetch(ctx)
	status.CheckedAt = c.Now().UTC().Format(time.RFC3339)
	c.mu.Lock()
	c.status, c.manual = status, c.checkingManual
	c.checking, c.checkingManual = nil, false
	c.mu.Unlock()
	close(done)
	return c.Status(ctx)
}

type release struct {
	TagName     string `json:"tag_name"`
	HTMLURL     string `json:"html_url"`
	Body        string `json:"body"`
	PublishedAt string `json:"published_at"`
	Draft       bool   `json:"draft"`
	Prerelease  bool   `json:"prerelease"`
}

func (c *Checker) fetch(ctx context.Context) Status {
	failed := func(problem string) Status { return Status{State: "failed", Problem: problem} }
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Endpoint, nil)
	if err != nil {
		return failed("Could not build the update request.")
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", "AgentChat-update-check")
	response, err := c.Client.Do(request)
	if err != nil {
		return failed("Could not reach GitHub. Check the network and try again.")
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusNotFound:
		return failed("No public release was found.")
	case response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusTooManyRequests:
		return failed("GitHub is limiting requests. The app tries again later.")
	case response.StatusCode != http.StatusOK:
		return failed(fmt.Sprintf("GitHub answered %d.", response.StatusCode))
	}
	var latest release
	if err := json.NewDecoder(io.LimitReader(response.Body, maxBody)).Decode(&latest); err != nil {
		return failed("GitHub's answer could not be read.")
	}
	next, ok := parseVersion(latest.TagName)
	if !ok || latest.Draft || latest.Prerelease || latest.HTMLURL != releaseTagURL+latest.TagName {
		return failed("The latest release has no usable version.")
	}
	status := Status{Latest: latest.TagName, URL: latest.HTMLURL, PublishedAt: latest.PublishedAt, Notes: truncate(latest.Body, maxNotes)}
	running, ok := parseVersion(c.Current)
	switch {
	case !ok:
		status.State = "development"
	case less(running, next):
		status.State = "available"
	default:
		status.State = "current"
	}
	return status
}

// parseVersion accepts the same canonical stable tag syntax as release builds.
func parseVersion(tag string) ([3]int, bool) {
	var version [3]int
	if !strings.HasPrefix(tag, "v") {
		return version, false
	}
	parts := strings.Split(tag[1:], ".")
	if len(parts) != len(version) {
		return version, false
	}
	for i, part := range parts {
		if len(part) == 0 || len(part) > 9 || (len(part) > 1 && part[0] == '0') ||
			strings.ContainsFunc(part, func(r rune) bool { return r < '0' || r > '9' }) {
			return version, false
		}
		version[i], _ = strconv.Atoi(part)
	}
	return version, true
}

func less(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

func truncate(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8Start(text[cut]) {
		cut--
	}
	return text[:cut] + "\n\n…"
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }
