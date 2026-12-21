package checks

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNPMMetadataBrokerRestrictsRequestToPackageNames(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         bool
	}{
		{http.MethodGet, "/jsdom", true},
		{http.MethodGet, "/@scope%2fdependency", true},
		{http.MethodGet, "/jsdom/-/jsdom-26.1.0.tgz", false},
		{http.MethodGet, "/jsdom?url=https://other.invalid", false},
		{http.MethodGet, "/%2e%2e", false},
		{http.MethodPost, "/jsdom", false},
		{http.MethodGet, "http://other.invalid/jsdom", false},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			if _, allowed := npmMetadataName(httptest.NewRequest(tc.method, tc.path, nil)); allowed != tc.want {
				t.Fatalf("allowed = %t, want %t", allowed, tc.want)
			}
		})
	}
}

func TestNPMLockRejectsTransitiveSourceBeforeHydration(t *testing.T) {
	pkg := []byte(`{"dependencies":{"example":"1.0.0"}}`)
	hash := "sha512-" + base64.StdEncoding.EncodeToString(make([]byte, 64))
	for _, tc := range []struct {
		url, integrity, dependency string
		valid                      bool
	}{
		{npmRegistry + "/transitive/-/transitive-1.0.0.tgz", hash, "^1.0.0", true},
		{"https://other.invalid/transitive/-/transitive-1.0.0.tgz", hash, "^1.0.0", false},
		{npmRegistry + "/elsewhere/-/elsewhere-1.0.0.tgz", hash, "^1.0.0", false},
		{npmRegistry + "/transitive/-/transitive-1.0.0.tgz?unsafe=1", hash, "^1.0.0", false},
		{npmRegistry + "/transitive/-/transitive-1.0.0.tgz", "sha1-invalid", "^1.0.0", false},
		{npmRegistry + "/transitive/-/transitive-1.0.0.tgz", hash, "file:../outside", false},
	} {
		lock, err := json.Marshal(map[string]any{"lockfileVersion": 3, "packages": map[string]any{
			"": map[string]any{"dependencies": map[string]string{"example": "1.0.0"}},
			"node_modules/example": map[string]any{"version": "1.0.0",
				"resolved": npmRegistry + "/example/-/example-1.0.0.tgz", "integrity": hash,
				"dependencies": map[string]string{"transitive": tc.dependency}},
			"node_modules/transitive": map[string]string{"version": "1.0.0", "resolved": tc.url, "integrity": tc.integrity},
		}})
		if err != nil {
			t.Fatal(err)
		}
		tarballs, err := lockedNPMTarballs(pkg, lock)
		if tc.valid && (len(tarballs) != 2 || err != nil) || !tc.valid && (len(tarballs) != 0 || err == nil) {
			t.Fatalf("source %q, valid %t: got %d plans, error %v", tc.url, tc.valid, len(tarballs), err)
		}
	}
}
