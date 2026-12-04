package service

import (
	"bytes"
	"os/exec"
	"testing"
)

// providerFixtureWire adapts ordinary structured fake replies to the schema
// actually offered for the marked Root dialect; other replies are untouched.
func providerFixtureWire(t *testing.T, j job, body []byte) []byte {
	t.Helper()
	if j.Request.CurrentRootRequestSource == "" || j.Request.RootExistingTask != nil || j.Request.StandingGuidanceProjectIDs == nil || len(*j.Request.StandingGuidanceProjectIDs) == 0 {
		return body
	}
	cmd := exec.Command("jq", "-c", `.guidance_edit = null`)
	cmd.Stdin = bytes.NewReader(body)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return out
}
