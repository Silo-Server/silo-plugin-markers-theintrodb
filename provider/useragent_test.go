package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// userAgentCapture serves both the lookup and the submit route, recording the
// User-Agent of each request in order.
func userAgentCapture(t *testing.T) (*Provider, *[]string) {
	t.Helper()
	var agents []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agents = append(agents, r.Header.Get("User-Agent"))
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(`{"ok":true,"submissions":[{"id":"abc","status":"pending"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"tvdb_id":123,"type":"tv","season":1,"episode":2,"intro":[{"start_ms":null,"end_ms":60000}]}`))
	}))
	t.Cleanup(srv.Close)
	c := NewClient("secret-key")
	c.SetBaseURL(srv.URL)
	return NewProvider(c), &agents
}

func submissionRequest(algorithm string) SubmissionRequest {
	return SubmissionRequest{
		Kind:          ItemKindEpisode,
		ExternalIDs:   map[string]string{ExternalIDKeyTVDB: "123"},
		SeasonNumber:  1,
		EpisodeNumber: 2,
		Segment:       MarkerKindIntro,
		Start:         nil,
		End:           ptrDur(60 * time.Second),
		Duration:      30 * time.Minute,
		Algorithm:     algorithm,
	}
}

func TestSubmitMarkerNamesTheDetectionAlgorithmInTheUserAgent(t *testing.T) {
	// TheIntroDB stores a submission's User-Agent and shows it to its
	// moderators, so this is where the detector version has to appear for
	// them to tell how a marker was produced.
	const (
		product         = "Silo-Server-TheIntroDB-Plugin/1.2"
		url             = "+https://github.com/Silo-Server/silo-plugin-markers-theintrodb"
		plainSubmission = product + " (" + url + ")"
	)
	for _, tc := range []struct {
		name      string
		algorithm string
		want      string
	}{
		{
			name:      "current detector",
			algorithm: "chromaprint:v5",
			want:      product + " (detection=chromaprint:v5; " + url + ")",
		},
		{
			name:      "superseded detector",
			algorithm: "chromaprint:v4",
			want:      product + " (detection=chromaprint:v4; " + url + ")",
		},
		{
			name:      "person placed marker",
			algorithm: "manual:v1",
			want:      product + " (detection=manual:v1; " + url + ")",
		},
		{
			name:      "surrounding space",
			algorithm: "  chromaprint:v5  ",
			want:      product + " (detection=chromaprint:v5; " + url + ")",
		},
		{
			name:      "no algorithm",
			algorithm: "",
			want:      plainSubmission,
		},
		{
			// The host owns the alphabet, so an identifier this plugin does not
			// name itself is carried as it is.
			name:      "another host's identifier",
			algorithm: "custom/detector:v1",
			want:      product + " (detection=custom/detector:v1; " + url + ")",
		},
		{
			// A comment ends at ")", so a value that would close it early is
			// dropped rather than mangled.
			name:      "closing parenthesis",
			algorithm: "chromaprint:v5)",
			want:      plainSubmission,
		},
		{
			name:      "opening parenthesis",
			algorithm: "chromaprint:(v5",
			want:      plainSubmission,
		},
		{
			name:      "backslash",
			algorithm: `chromaprint\v5`,
			want:      plainSubmission,
		},
		{
			name:      "header injection",
			algorithm: "chromaprint:v5\r\nX-Thing: 1",
			want:      plainSubmission,
		},
		{
			name:      "non ascii",
			algorithm: "chromaprint:v5\u2713",
			want:      plainSubmission,
		},
		{
			name:      "longest kept",
			algorithm: strings.Repeat("v", maxDetectionLength),
			want:      product + " (detection=" + strings.Repeat("v", maxDetectionLength) + "; " + url + ")",
		},
		{
			name:      "over long",
			algorithm: strings.Repeat("v", maxDetectionLength+1),
			want:      plainSubmission,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, agents := userAgentCapture(t)
			if _, err := p.SubmitMarker(context.Background(), submissionRequest(tc.algorithm)); err != nil {
				t.Fatalf("SubmitMarker: %v", err)
			}
			if got := (*agents)[0]; got != tc.want {
				t.Errorf("submit User-Agent = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLookupAndStatsKeepThePlainClientIdentity(t *testing.T) {
	// Only a submission has a marker whose provenance the host can name.
	// Lookups and account statistics send the identity the plugin has always
	// sent.
	const want = "Silo-Server-TheIntroDB-Plugin/1.0 (+https://github.com/Silo-Server/silo-plugin-markers-theintrodb)"
	p, agents := userAgentCapture(t)
	if _, err := p.FetchMarkers(context.Background(), Request{
		Kind:          ItemKindEpisode,
		ExternalIDs:   map[string]string{ExternalIDKeyTVDB: "123"},
		SeasonNumber:  1,
		EpisodeNumber: 2,
		Duration:      30 * time.Minute,
	}); err != nil {
		t.Fatalf("FetchMarkers: %v", err)
	}
	if _, err := p.FetchUserStats(context.Background()); err != nil {
		t.Fatalf("FetchUserStats: %v", err)
	}
	if len(*agents) != 2 {
		t.Fatalf("requests = %d, want one lookup and one stats request", len(*agents))
	}
	for i, got := range *agents {
		if got != want {
			t.Errorf("request %d User-Agent = %q, want %q", i, got, want)
		}
	}
}
