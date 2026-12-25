package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// reportRequest is an episode report as the host sends it: the series ids, the
// numbering Silo used for the episode, and its season and episode.
func reportRequest() *pluginv1.ReportMarkerRequest {
	season := int32(2)
	return &pluginv1.ReportMarkerRequest{
		ItemType:         "episode",
		ExternalIds:      &pluginv1.MarkerExternalIDs{TvdbId: "76475", TmdbId: "1396"},
		SeasonNumber:     &season,
		EpisodeNumber:    4,
		Segment:          "intro",
		EpisodeNumbering: "tvdb",
	}
}

// The report must address TheIntroDB exactly as the lookup did: one id, chosen
// from the numbering the host used, or the flag lands on another episode.
func TestReportMarkerAddressesTheIntroDBTheHostResolved(t *testing.T) {
	var gotBody map[string]any
	server := testMarkerServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message":"Media flagged successfully"}`))
	}, "configured-key")

	resp, err := server.ReportMarker(context.Background(), reportRequest())
	if err != nil {
		t.Fatalf("ReportMarker: %v", err)
	}
	if resp.GetOutcome() != pluginv1.MarkerReportOutcome_MARKER_REPORT_OUTCOME_REPORTED {
		t.Fatalf("outcome = %v, want REPORTED", resp.GetOutcome())
	}
	if resp.GetDetail() != "Media flagged successfully" {
		t.Fatalf("detail = %q, want the service's message", resp.GetDetail())
	}
	if got, _ := gotBody["tvdb_id"].(float64); got != 76475 {
		t.Fatalf("tvdb_id = %v, want the series id the host used", gotBody["tvdb_id"])
	}
	if got, _ := gotBody["season"].(float64); got != 2 {
		t.Fatalf("season = %v, want 2", gotBody["season"])
	}
	if got, _ := gotBody["episode"].(float64); got != 4 {
		t.Fatalf("episode = %v, want 4", gotBody["episode"])
	}
	if got, _ := gotBody["type"].(string); got != "tv" {
		t.Fatalf("type = %q, want tv", got)
	}
}

// A repeat report is settled: the viewer is told the segment is already known
// about rather than shown a failure.
func TestReportMarkerTreatsARepeatAsSettled(t *testing.T) {
	server := testMarkerServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"message":"You have already flagged this media"}`))
	}, "configured-key")

	resp, err := server.ReportMarker(context.Background(), reportRequest())
	if err != nil {
		t.Fatalf("ReportMarker: %v", err)
	}
	if resp.GetOutcome() != pluginv1.MarkerReportOutcome_MARKER_REPORT_OUTCOME_ALREADY_REPORTED {
		t.Fatalf("outcome = %v, want ALREADY_REPORTED", resp.GetOutcome())
	}
}

// Without a key the plugin cannot report at all: that is missing operator
// configuration, so the host is told so instead of the viewer seeing a failure.
func TestReportMarkerWithoutAKeyIsAPrecondition(t *testing.T) {
	server := testMarkerServer(t, func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("no request may be sent without a key")
	}, "")

	_, err := server.ReportMarker(context.Background(), reportRequest())
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("code = %v, want FailedPrecondition (%v)", status.Code(err), err)
	}
}

// An episode the host could not place in a season must not be guessed at.
func TestReportMarkerRefusesAnEpisodeWithoutASeason(t *testing.T) {
	server := testMarkerServer(t, func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("a refused report must not reach TheIntroDB")
	}, "configured-key")

	req := reportRequest()
	req.SeasonNumber = nil

	resp, err := server.ReportMarker(context.Background(), req)
	if err != nil {
		t.Fatalf("ReportMarker: %v", err)
	}
	if resp.GetOutcome() != pluginv1.MarkerReportOutcome_MARKER_REPORT_OUTCOME_REFUSED {
		t.Fatalf("outcome = %v, want REFUSED", resp.GetOutcome())
	}
	if resp.GetReason() != "episode_not_placeable" {
		t.Fatalf("reason = %q, want episode_not_placeable", resp.GetReason())
	}
}

func TestReportMarkerRejectsAKindThisProviderDoesNotServe(t *testing.T) {
	server := testMarkerServer(t, func(_ http.ResponseWriter, _ *http.Request) {}, "configured-key")

	req := reportRequest()
	req.Segment = "chapters"

	_, err := server.ReportMarker(context.Background(), req)
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument", status.Code(err))
	}
}

// A segment is only reportable while a report could actually be sent: the host
// draws its control from this flag.
func TestFetchedSegmentsAreReportableOnlyWithAKey(t *testing.T) {
	body := `{"tvdb_id":123,"type":"tv","season":1,"episode":2,
		"intro":[{"start_ms":null,"end_ms":60000}],
		"credits":[{"start_ms":1450000,"end_ms":null}]}`

	for _, tc := range []struct {
		name string
		key  string
		want bool
	}{
		{name: "configured key", key: "configured-key", want: true},
		{name: "no key", key: "", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := testMarkerServer(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}, tc.key)

			resp, err := server.FetchMarkers(context.Background(), &pluginv1.FetchMarkersRequest{
				ItemType:        "episode",
				ExternalIds:     &pluginv1.MarkerExternalIDs{TvdbId: "123"},
				SeasonNumber:    1,
				EpisodeNumber:   2,
				DurationSeconds: 1500,
			})
			if err != nil {
				t.Fatalf("FetchMarkers: %v", err)
			}
			if len(resp.GetMarkers()) == 0 {
				t.Fatal("expected markers")
			}
			for _, marker := range resp.GetMarkers() {
				if marker.GetReportable() != tc.want {
					t.Fatalf("%s reportable = %v, want %v", marker.GetSegment(), marker.GetReportable(), tc.want)
				}
			}
		})
	}
}
