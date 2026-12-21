package update

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func checker(t *testing.T, current string, status int, body string) *Checker {
	t.Helper()
	c := New(current, func(context.Context) bool { return true })
	c.Client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("User-Agent") != "AgentChat-update-check" || r.Header.Get("Authorization") != "" {
			t.Errorf("request headers = %v", r.Header)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	c.Now = func() time.Time { return time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC) }
	return c
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const releaseJSON = `{"tag_name":"v1.2.0","html_url":"https://github.com/TKrisee/agent-chat/releases/tag/v1.2.0","body":"### What's new\n- Settings sections","published_at":"2026-12-22T10:00:00Z"}`

func TestNewerReleaseIsOffered(t *testing.T) {
	got := checker(t, "v1.1.0", 200, releaseJSON).Check(context.Background())
	if got.State != "available" || got.Latest != "v1.2.0" || got.Current != "v1.1.0" || !strings.HasPrefix(got.URL, "https://github.com/") || !strings.Contains(got.Notes, "Settings sections") || got.CheckedAt != "2026-12-21T12:00:00Z" {
		t.Fatalf("status = %+v", got)
	}
}

func TestSameOrNewerRunningVersionIsCurrent(t *testing.T) {
	for _, current := range []string{"v1.2.0", "v1.10.0", "v2.0.0"} {
		if got := checker(t, current, 200, releaseJSON).Check(context.Background()); got.State != "current" {
			t.Fatalf("%s: status = %+v", current, got)
		}
	}
}

func TestDevelopmentBuildShowsLatestWithoutOffering(t *testing.T) {
	if got := checker(t, "", 200, releaseJSON).Check(context.Background()); got.State != "development" || got.Latest != "v1.2.0" {
		t.Fatalf("status = %+v", got)
	}
}

func TestUnusableAnswersFail(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
	}{
		"missing":    {404, `{}`},
		"limited":    {403, `{}`},
		"broken":     {200, `{`},
		"bad tag":    {200, `{"tag_name":"nightly","html_url":"https://github.com/x"}`},
		"other repo": {200, strings.ReplaceAll(releaseJSON, "TKrisee/agent-chat", "different/project")},
		"other tag":  {200, strings.ReplaceAll(releaseJSON, "/tag/v1.2.0", "/tag/v9.0.0")},
		"beta tag":   {200, strings.ReplaceAll(releaseJSON, "v1.2.0", "v1.2.0-beta")},
		"other url":  {200, `{"tag_name":"v9.0.0","html_url":"https://example.com/v9"}`},
		"prerelease": {200, `{"tag_name":"v9.0.0","html_url":"https://github.com/x","prerelease":true}`},
	}
	for name, tc := range cases {
		got := checker(t, "v1.1.0", tc.status, tc.body).Check(context.Background())
		if got.State != "failed" || got.Problem == "" || got.Latest != "" {
			t.Fatalf("%s: status = %+v", name, got)
		}
	}
}

func TestStatusBeforeAnyCheck(t *testing.T) {
	c := New("v1.1.0", func(context.Context) bool { return false })
	if got := c.Status(context.Background()); got.State != "off" || got.Current != "v1.1.0" {
		t.Fatalf("status = %+v", got)
	}
	c.Enabled = func(context.Context) bool { return true }
	if got := c.Status(context.Background()); got.State != "unchecked" {
		t.Fatalf("status = %+v", got)
	}
}

func TestLongNotesAreCut(t *testing.T) {
	long := strings.Repeat("é", maxNotes)
	if got := truncate(long, maxNotes); len(got) > maxNotes+8 || !strings.HasSuffix(got, "…") || !strings.HasPrefix(got, "é") {
		t.Fatalf("truncate kept %d bytes", len(got))
	}
}

func TestUpdateNeverFollowsRedirect(t *testing.T) {
	c := New("v1.1.0", nil)
	calls := 0
	c.Client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.String() != LatestRelease {
			t.Fatal("redirect target received an update request")
		}
		return &http.Response{StatusCode: http.StatusFound, Header: http.Header{
			"Location": []string{"https://example.invalid/release"},
		}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	if got := c.Check(t.Context()); got.State != "failed" || calls != 1 {
		t.Fatalf("unexpected redirect outcome: %#v, %d calls", got, calls)
	}
}

func TestUpdateStableVersionAndManualCheckWithScheduleOff(t *testing.T) {
	c := checker(t, "v1.2.0-beta", http.StatusOK, releaseJSON)
	if got := c.Check(t.Context()); got.State != "development" {
		t.Fatalf("nonstable build evaluated as release: %s", got.State)
	}
	c.Current = "v1.1.0"
	if got := c.check(t.Context(), false); got.State != "available" {
		t.Fatalf("automatic check returned %s", got.State)
	}
	c.Enabled = func(context.Context) bool { return false }
	if got := c.Status(t.Context()); got.State != "off" || got.URL != "" {
		t.Fatalf("automatic notice remained active when disabled: %#v", got)
	}
	if got := c.Check(t.Context()); got.State != "available" || c.Status(t.Context()).State != "available" {
		t.Fatalf("manual check unavailable with schedule off: %#v", got)
	}
}
