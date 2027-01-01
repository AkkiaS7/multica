package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const testForkReleaseRepository = "example-owner/multica"

// setReleaseRepository simulates a build linked with
// -X ...cli.releaseRepository=<repo> and restores the default afterwards.
func setReleaseRepository(t *testing.T, repo string) {
	t.Helper()
	prev := releaseRepository
	releaseRepository = repo
	t.Cleanup(func() { releaseRepository = prev })
}

func TestReleaseRepositoryDefaultsToUpstream(t *testing.T) {
	got, err := ReleaseRepository()
	if err != nil {
		t.Fatalf("ReleaseRepository() error = %v", err)
	}
	if got != "multica-ai/multica" {
		t.Fatalf("ReleaseRepository() = %q, want multica-ai/multica", got)
	}
	if isForkReleaseChannel() {
		t.Fatal("default build must not be a fork release channel")
	}
}

func TestReleaseRepositoryInjected(t *testing.T) {
	setReleaseRepository(t, " "+testForkReleaseRepository+" ")
	got, err := ReleaseRepository()
	if err != nil {
		t.Fatalf("ReleaseRepository() error = %v", err)
	}
	if got != testForkReleaseRepository {
		t.Fatalf("ReleaseRepository() = %q, want %q", got, testForkReleaseRepository)
	}
	if !isForkReleaseChannel() {
		t.Fatal("injected non-default repository must be a fork release channel")
	}
}

func TestReleaseRepositoryUpstreamCaseInsensitive(t *testing.T) {
	setReleaseRepository(t, "Multica-AI/Multica")
	if isForkReleaseChannel() {
		t.Fatal("official repository in another case must stay on the official channel")
	}
}

func TestReleaseRepositoryRejectsMalformedValues(t *testing.T) {
	for _, repo := range []string{
		"",
		"multica",
		"/multica",
		"owner/",
		"owner/name/extra",
		"owner/..",
		"owner/.",
		"-owner/name",
		"owner/na me",
		"owner/name?x=1",
		"owner/name#frag",
		"../../evil/name",
	} {
		t.Run(repo, func(t *testing.T) {
			setReleaseRepository(t, repo)
			if got, err := ReleaseRepository(); err == nil {
				t.Fatalf("ReleaseRepository() = %q, want error", got)
			}
		})
	}
}

func TestReleaseRequestsUseInjectedRepository(t *testing.T) {
	setReleaseRepository(t, testForkReleaseRepository)
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.EscapedPath())
		var tag string
		switch r.URL.EscapedPath() {
		case "/repos/" + testForkReleaseRepository + "/releases/latest":
			tag = "v0.15.0-selfhost.2"
		case "/repos/" + testForkReleaseRepository + "/releases/tags/v0.15.0-selfhost.2":
			tag = "v0.15.0-selfhost.2"
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(GitHubRelease{
			TagName: tag,
			Assets: []GitHubReleaseAsset{{
				Name:               "checksums.txt",
				BrowserDownloadURL: "https://github.example/" + testForkReleaseRepository + "/checksums.txt",
			}},
		})
	}))
	defer server.Close()
	t.Setenv(releaseAPIBaseURLEnv, server.URL)
	t.Setenv(releaseDownloadBaseURLEnv, "")

	latest, err := FetchLatestRelease()
	if err != nil {
		t.Fatalf("FetchLatestRelease() error = %v", err)
	}
	byTag, err := fetchReleaseByTag(latest.TagName)
	if err != nil {
		t.Fatalf("fetchReleaseByTag() error = %v", err)
	}
	want := []string{
		"/repos/" + testForkReleaseRepository + "/releases/latest",
		"/repos/" + testForkReleaseRepository + "/releases/tags/v0.15.0-selfhost.2",
	}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Fatalf("request paths = %v, want %v", paths, want)
	}
	// With no download mirror configured, the asset URL returned by the
	// release metadata is used verbatim.
	asset := byTag.Assets[0]
	if got := releaseAssetDownloadURL(asset.Name, byTag.TagName, asset.BrowserDownloadURL); got != asset.BrowserDownloadURL {
		t.Fatalf("download URL = %q, want release asset URL %q", got, asset.BrowserDownloadURL)
	}
}

func TestReleaseRequestsFailClosedOnMalformedRepository(t *testing.T) {
	setReleaseRepository(t, "not-a-repo")
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer server.Close()
	t.Setenv(releaseAPIBaseURLEnv, server.URL)

	if _, err := FetchLatestRelease(); err == nil {
		t.Fatal("FetchLatestRelease() error = nil, want invalid repository error")
	}
	if _, err := fetchReleaseByTag("v1.2.3"); err == nil {
		t.Fatal("fetchReleaseByTag() error = nil, want invalid repository error")
	}
	if _, err := UpdateViaDownload("v1.2.3"); err == nil {
		t.Fatal("UpdateViaDownload() error = nil, want invalid repository error")
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("release API received %d requests, want 0", n)
	}
}

func TestUpstreamChannelRejectsSelfhostVersions(t *testing.T) {
	for _, v := range []string{"v0.15.0-selfhost.2", "0.15.0-selfhost.1"} {
		if IsReleaseVersion(v) {
			t.Fatalf("IsReleaseVersion(%q) = true on the official channel", v)
		}
	}
	if IsNewerVersion("v0.15.0-selfhost.2", "v0.15.0") {
		t.Fatal("official channel must not treat a selfhost tag as newer")
	}
	if IsNewerVersion("v0.15.1", "v0.15.0-selfhost.2") {
		t.Fatal("official channel must not parse a selfhost current version")
	}
}

func TestForkChannelIsReleaseVersion(t *testing.T) {
	setReleaseRepository(t, testForkReleaseRepository)
	tests := []struct {
		in   string
		want bool
	}{
		{"v0.15.0-selfhost.2", true},
		{"0.15.0-selfhost.10", true},
		{"  v0.15.0-selfhost.1  ", true},
		{"v0.15.0", true},
		{"v0.15.0-selfhost.0", false},
		{"v0.15.0-selfhost.02", false},
		{"v0.15.0-selfhost.", false},
		{"v0.15.0-selfhost.x", false},
		{"v0.15.0-selfhost.2-3-gabc1234", false},
		{"v0.15.0-selfhost.2-3-gabc1234-dirty", false},
		{"v0.15.0-selfhost.2-dirty", false},
		{"v0.15.0-3-gabc1234", false},
		{"v0.15-selfhost.2", false},
		{"v0.15.0.1-selfhost.2", false},
		{"v0.15.0-rc.1-selfhost.2", false},
		{"v0.15.0-selfhost.1-selfhost.2", false},
		{"v0.15.0-SELFHOST.2", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			if got := IsReleaseVersion(tt.in); got != tt.want {
				t.Fatalf("IsReleaseVersion(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestForkChannelIsNewerVersion(t *testing.T) {
	setReleaseRepository(t, testForkReleaseRepository)
	tests := []struct {
		name            string
		latest, current string
		want            bool
	}{
		{"sequence bump compares numerically", "v0.15.0-selfhost.10", "v0.15.0-selfhost.2", true},
		{"sequence 2 is not newer than 10", "v0.15.0-selfhost.2", "v0.15.0-selfhost.10", false},
		{"next sequence", "v0.15.0-selfhost.3", "v0.15.0-selfhost.2", true},
		{"upstream base bump beats higher sequence", "v0.16.0-selfhost.1", "v0.15.0-selfhost.9", true},
		{"older base with higher sequence is a downgrade", "v0.15.0-selfhost.9", "v0.16.0-selfhost.1", false},
		{"same version", "v0.15.0-selfhost.2", "v0.15.0-selfhost.2", false},
		{"same version mixed prefix", "0.15.0-selfhost.2", "v0.15.0-selfhost.2", false},
		{"sequence downgrade", "v0.15.0-selfhost.1", "v0.15.0-selfhost.2", false},
		{"selfhost is newer than plain same base", "v0.15.0-selfhost.1", "v0.15.0", true},
		{"plain same base is older than selfhost", "v0.15.0", "v0.15.0-selfhost.1", false},
		{"plain newer base", "v0.16.0", "v0.15.0-selfhost.3", true},
		{"current dev build is never upgraded", "v0.15.0-selfhost.3", "v0.15.0-selfhost.2-4-gabc1234", false},
		{"latest dev build is never installed", "v0.15.0-selfhost.3-1-gabc1234", "v0.15.0-selfhost.2", false},
		{"zero sequence rejected", "v0.15.0-selfhost.0", "v0.14.1", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsNewerVersion(tt.latest, tt.current); got != tt.want {
				t.Fatalf("IsNewerVersion(%q, %q) = %v, want %v", tt.latest, tt.current, got, tt.want)
			}
		})
	}
}

func TestForkReleasePageAndDownloads(t *testing.T) {
	setReleaseRepository(t, testForkReleaseRepository)
	const base = "/" + testForkReleaseRepository + "/releases"
	const tag = "v1.2.3-selfhost.2"
	const asset = "multica-cli-1.2.3-selfhost.2-linux-amd64.tar.gz"
	srv := useReleasesPage(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case base + "/latest":
			http.Redirect(w, r, base+"/tag/"+tag, http.StatusFound)
		case base + "/download/" + tag + "/checksums.txt":
			w.Write([]byte("abc  " + asset + "\n"))
		default:
			http.NotFound(w, r)
		}
	})
	latest, err := FetchLatestRelease()
	if err != nil || latest.TagName != tag {
		t.Fatalf("latest = %+v, err = %v", latest, err)
	}
	archive, err := resolveReleaseArchive(tag, "linux", "amd64", 0)
	if err != nil || archive.url != srv.URL+base+"/download/"+tag+"/"+asset {
		t.Fatalf("archive = %+v, err = %v", archive, err)
	}
}
