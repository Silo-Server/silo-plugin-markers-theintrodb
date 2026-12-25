package main

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/Silo-Server/silo-plugin-markers-introdb/provider"
	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	publicmanifest "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
)

var version string

//go:embed manifest.json
var manifestJSON []byte

type runtimeServer struct {
	pluginv1.UnimplementedRuntimeServer

	manifest *pluginv1.PluginManifest
	provider *provider.Provider
	client   *provider.Client
}

type markerServer struct {
	pluginv1.UnimplementedMarkerProviderServer
	runtime *runtimeServer
}

func (s *runtimeServer) GetManifest(context.Context, *pluginv1.GetManifestRequest) (*pluginv1.GetManifestResponse, error) {
	return &pluginv1.GetManifestResponse{Manifest: s.manifest}, nil
}

func (s *runtimeServer) Configure(_ context.Context, req *pluginv1.ConfigureRequest) (*pluginv1.ConfigureResponse, error) {
	apiKey := apiKeyFromConfig(req.GetConfig())
	s.client.SetAPIKey(apiKey)
	return &pluginv1.ConfigureResponse{}, nil
}

func (s *markerServer) FetchMarkers(ctx context.Context, req *pluginv1.FetchMarkersRequest) (*pluginv1.FetchMarkersResponse, error) {
	res, err := s.runtime.provider.FetchMarkers(ctx, requestFromProto(req))
	if err != nil {
		return nil, providerError(err)
	}
	out := &pluginv1.FetchMarkersResponse{}
	reportable := s.reportable()
	for _, marker := range res.Markers {
		segment := &pluginv1.MarkerSegment{
			Segment:         markerKindName(marker.Kind),
			Confidence:      marker.Confidence,
			SubmissionCount: int32(marker.SubmissionCount),
			Algorithm:       marker.Algorithm,
			// Only a segment the provider would accept a report for now carries
			// the flag; a host draws the control from it.
			Reportable: reportable,
		}
		// An absent answer leaves start_seconds and end_seconds unset
		// (marker_provider.proto, MarkerSegment.absent).
		if marker.Absent {
			segment.Absent = true
		} else {
			start := marker.Start.Seconds()
			end := marker.End.Seconds()
			segment.StartSeconds = &start
			segment.EndSeconds = &end
		}
		out.Markers = append(out.Markers, segment)
	}
	return out, nil
}

func (s *markerServer) SubmitMarker(ctx context.Context, req *pluginv1.SubmitMarkerRequest) (*pluginv1.SubmitMarkerResponse, error) {
	res, err := s.runtime.provider.SubmitMarker(ctx, submissionFromProto(req))
	if err != nil {
		return nil, providerError(err)
	}
	return &pluginv1.SubmitMarkerResponse{
		SubmissionId: res.ID,
		Status:       res.Status,
		Weight:       res.Weight,
	}, nil
}

// ReportMarker tells TheIntroDB that the segment Silo is showing for this item
// is wrong. The host resolved the item and its numbering before calling, so the
// address here is the one the markers were fetched with.
func (s *markerServer) ReportMarker(ctx context.Context, req *pluginv1.ReportMarkerRequest) (*pluginv1.ReportMarkerResponse, error) {
	kind := itemKind(strings.ToLower(strings.TrimSpace(req.GetItemType())))
	if kind == 0 {
		return nil, status.Error(codes.InvalidArgument, `item_type must be "movie" or "episode"`)
	}
	segment := markerKind(strings.ToLower(strings.TrimSpace(req.GetSegment())))
	if segment == 0 {
		return nil, status.Errorf(codes.InvalidArgument, "segment %q is not one this provider serves", req.GetSegment())
	}

	var seasonNumber *int
	if req.SeasonNumber != nil {
		season := int(req.GetSeasonNumber())
		seasonNumber = &season
	}

	// The host resolves the item and its numbering, so the request is taken as
	// addressed: NewTarget applies the same ID rules a lookup does, and the
	// season presence rules out an episode the host could not place.
	result, err := s.runtime.provider.Report(ctx, provider.ReportRequest{
		Kind:          kind,
		ExternalIDs:   externalIDs(req.GetExternalIds()),
		SeasonNumber:  seasonNumber,
		EpisodeNumber: int(req.GetEpisodeNumber()),
		Episode:       episodeFromProto(req.GetEpisodeExternalIds(), req.GetEpisodeNumbering(), req.GetEpisodeTitle()),
		Segment:       segment,
	})
	if err != nil {
		if errors.Is(err, provider.ErrReportingUnconfigured) {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
		return nil, providerError(err)
	}

	out := &pluginv1.ReportMarkerResponse{Reason: result.Reason, Detail: result.Detail}
	switch result.Outcome {
	case provider.ReportOutcomeReported:
		out.Outcome = pluginv1.MarkerReportOutcome_MARKER_REPORT_OUTCOME_REPORTED
	case provider.ReportOutcomeAlreadyReported:
		out.Outcome = pluginv1.MarkerReportOutcome_MARKER_REPORT_OUTCOME_ALREADY_REPORTED
	default:
		out.Outcome = pluginv1.MarkerReportOutcome_MARKER_REPORT_OUTCOME_REFUSED
	}
	return out, nil
}

// reportable says whether a segment of this provider can be reported right now.
// A report is sent with the operator's key, so without one, or while TheIntroDB
// is refusing it, there is nothing a viewer could do with a report control.
func (s *markerServer) reportable() bool {
	return s.runtime.client != nil && s.runtime.client.CanReport()
}

func (s *markerServer) GetMarkerProviderStats(ctx context.Context, _ *pluginv1.GetMarkerProviderStatsRequest) (*pluginv1.MarkerProviderStatsResponse, error) {
	stats, err := s.runtime.provider.FetchUserStats(ctx)
	if err != nil {
		return nil, providerError(err)
	}
	return &pluginv1.MarkerProviderStatsResponse{
		Total:          int32(stats.Total),
		Accepted:       int32(stats.Accepted),
		Pending:        int32(stats.Pending),
		Rejected:       int32(stats.Rejected),
		AcceptanceRate: stats.AcceptanceRate,
		CurrentStreak:  int32(stats.CurrentStreak),
		BestStreak:     int32(stats.BestStreak),
	}, nil
}

func main() {
	manifest, err := loadManifest()
	if err != nil {
		panic(err)
	}
	client := provider.NewClient("")
	rt := &runtimeServer{
		manifest: manifest,
		client:   client,
		provider: provider.NewProvider(client),
	}
	runtime.Serve(runtime.ServeConfig{
		Servers: runtime.CapabilityServers{
			Runtime: rt,
			// The same value serves MarkerReporting: the runtime registers that
			// separate service when the marker server implements it.
			MarkerProvider: &markerServer{runtime: rt},
		},
	})
}

func loadManifest() (*pluginv1.PluginManifest, error) {
	manifest, err := publicmanifest.Load(manifestJSON)
	if err != nil {
		return nil, fmt.Errorf("load embedded manifest: %w", err)
	}
	if version != "" {
		manifest.Version = version
	}
	executablePath, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve executable path: %w", err)
	}
	binaryData, err := os.ReadFile(executablePath)
	if err != nil {
		return nil, fmt.Errorf("read executable %q: %w", executablePath, err)
	}
	checksum := sha256.Sum256(binaryData)
	manifest.Checksum = hex.EncodeToString(checksum[:])

	return manifest, nil
}

func apiKeyFromConfig(entries []*pluginv1.ConfigEntry) string {
	for _, entry := range entries {
		if entry == nil || entry.GetKey() != "account" || entry.GetValue() == nil {
			continue
		}
		if raw, ok := entry.GetValue().AsMap()["api_key"].(string); ok {
			return strings.TrimSpace(raw)
		}
	}
	return ""
}

func requestFromProto(req *pluginv1.FetchMarkersRequest) provider.Request {
	return provider.Request{
		Kind:          itemKind(req.GetItemType()),
		ExternalIDs:   externalIDs(req.GetExternalIds()),
		SeasonNumber:  int(req.GetSeasonNumber()),
		EpisodeNumber: int(req.GetEpisodeNumber()),
		Episode:       episodeFromProto(req.GetEpisodeExternalIds(), req.GetEpisodeNumbering(), req.GetEpisodeTitle()),
		Duration:      secondsDuration(req.GetDurationSeconds()),
		AcceptsAbsent: req.GetAcceptsAbsent(),
	}
}

func submissionFromProto(req *pluginv1.SubmitMarkerRequest) provider.SubmissionRequest {
	out := provider.SubmissionRequest{
		Kind:          itemKind(req.GetItemType()),
		ExternalIDs:   externalIDs(req.GetExternalIds()),
		SeasonNumber:  int(req.GetSeasonNumber()),
		EpisodeNumber: int(req.GetEpisodeNumber()),
		Episode:       episodeFromProto(req.GetEpisodeExternalIds(), req.GetEpisodeNumbering(), req.GetEpisodeTitle()),
		Segment:       markerKind(req.GetSegment()),
		Duration:      secondsDuration(req.GetDurationSeconds()),
		Algorithm:     strings.TrimSpace(req.GetAlgorithm()),
	}
	if req.StartSeconds != nil {
		start := secondsDuration(req.GetStartSeconds())
		out.Start = &start
	}
	if req.EndSeconds != nil {
		end := secondsDuration(req.GetEndSeconds())
		out.End = &end
	}
	return out
}

func episodeFromProto(ids *pluginv1.MarkerExternalIDs, numbering, title string) provider.Episode {
	return provider.Episode{
		ExternalIDs: externalIDs(ids),
		Numbering:   strings.TrimSpace(numbering),
		Title:       strings.TrimSpace(title),
	}
}

func externalIDs(ids *pluginv1.MarkerExternalIDs) map[string]string {
	out := map[string]string{}
	if ids == nil {
		return out
	}
	setID(out, provider.ExternalIDKeyTMDB, ids.GetTmdbId())
	setID(out, provider.ExternalIDKeyIMDB, ids.GetImdbId())
	setID(out, provider.ExternalIDKeyTVDB, ids.GetTvdbId())
	if providerIDs := ids.GetProviderIds(); providerIDs != nil {
		for key, value := range providerIDs.AsMap() {
			if s, ok := value.(string); ok {
				setID(out, strings.ToLower(strings.TrimSpace(key)), s)
			}
		}
	}
	return out
}

func setID(out map[string]string, key, value string) {
	if strings.TrimSpace(key) != "" && strings.TrimSpace(value) != "" {
		out[key] = strings.TrimSpace(value)
	}
}

func itemKind(kind string) provider.ItemKind {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "episode":
		return provider.ItemKindEpisode
	case "movie":
		return provider.ItemKindMovie
	default:
		return 0
	}
}

func markerKind(kind string) provider.MarkerKind {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "intro":
		return provider.MarkerKindIntro
	case "credits":
		return provider.MarkerKindCredits
	case "recap":
		return provider.MarkerKindRecap
	case "preview":
		return provider.MarkerKindPreview
	default:
		return 0
	}
}

func markerKindName(kind provider.MarkerKind) string {
	switch kind {
	case provider.MarkerKindIntro:
		return "intro"
	case provider.MarkerKindCredits:
		return "credits"
	case provider.MarkerKindRecap:
		return "recap"
	case provider.MarkerKindPreview:
		return "preview"
	default:
		return ""
	}
}

func secondsDuration(seconds float64) time.Duration {
	return time.Duration(seconds * float64(time.Second))
}

func providerError(err error) error {
	// InvalidArgument tells the host to record a permanent refusal rather
	// than retry a submission that cannot succeed.
	if errors.Is(err, provider.ErrUnsubmittable) {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	var retryErr *provider.RetryAfterError
	if !errors.As(err, &retryErr) || retryErr == nil {
		return err
	}
	st := status.New(codes.ResourceExhausted, retryErr.Error())
	if retryErr.RetryAfter <= 0 {
		return st.Err()
	}
	withDetails, detailErr := st.WithDetails(&errdetails.RetryInfo{
		RetryDelay: durationpb.New(retryErr.RetryAfter),
	})
	if detailErr != nil {
		return st.Err()
	}
	return withDetails.Err()
}
