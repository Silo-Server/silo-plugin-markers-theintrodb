package provider

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ReportRequest describes one item whose displayed segment a viewer says is
// wrong. The item fields follow Request: ExternalIDs names the title,
// SeasonNumber and EpisodeNumber place the episode in Silo's numbering, and
// Episode carries what the host knows about it.
type ReportRequest struct {
	Kind        ItemKind
	ExternalIDs map[string]string
	// SeasonNumber is nil when the host could not place the episode in a season.
	// Presence matters: unset is not specials, and guessing would flag another
	// episode.
	SeasonNumber  *int
	EpisodeNumber int
	Episode       Episode
	Segment       MarkerKind
}

// ReportOutcome is what TheIntroDB made of a report.
type ReportOutcome int

const (
	// ReportOutcomeReported means the service accepted the report.
	ReportOutcomeReported ReportOutcome = iota + 1
	// ReportOutcomeAlreadyReported means the account already held this report,
	// which is settled rather than a failure.
	ReportOutcomeAlreadyReported
	// ReportOutcomeRefused means the plugin declined and nothing was sent.
	ReportOutcomeRefused
)

// ReportResult is the outcome of a report, with the words the host can show.
type ReportResult struct {
	Outcome ReportOutcome
	// Reason is an open vocabulary explaining a refusal, e.g. "unsupported_media".
	Reason string
	// Detail is for the viewer or the administrator, in the plugin's own words.
	Detail string
}

// ErrReportingUnconfigured marks a report the plugin cannot send because the
// operator has not configured an API key. The host reports it as a missing
// precondition, not as a failed report.
var ErrReportingUnconfigured = errors.New("introdb: reporting requires the operator's TheIntroDB API key")

// Report tells TheIntroDB that the segment a host is showing for this item is
// wrong.
//
// The host resolves the item and its numbering, so the address is built the same
// way a lookup or a submission builds it: one ID, chosen by NewTarget, with the
// season and episode in that ID's numbering. A report carries no bounds, so the
// segment kind is checked only to reject a kind this provider cannot have
// served.
func (p *Provider) Report(ctx context.Context, req ReportRequest) (ReportResult, error) {
	if p == nil || p.client == nil {
		return refused("provider_unavailable", "TheIntroDB is not available right now."), nil
	}
	switch req.Segment {
	case MarkerKindIntro, MarkerKindCredits, MarkerKindRecap, MarkerKindPreview:
	default:
		return ReportResult{}, fmt.Errorf("%w: unknown segment kind %d", ErrUnsubmittable, req.Segment)
	}

	target, ok := NewTarget(req.Kind, req.ExternalIDs, req.Episode)
	if !ok {
		return refused("unsupported_media",
			"TheIntroDB cannot be addressed for this item with the identifiers Silo has."), nil
	}

	body := FlagRequest{}
	switch req.Kind {
	case ItemKindEpisode:
		if req.SeasonNumber == nil {
			return refused("episode_not_placeable",
				"Silo could not place this episode in a season, so the report could land on another episode."), nil
		}
		if !validCoordinates(*req.SeasonNumber, req.EpisodeNumber) {
			return ReportResult{}, fmt.Errorf("%w: season %d episode %d is outside TheIntroDB's range",
				ErrUnsubmittable, *req.SeasonNumber, req.EpisodeNumber)
		}
		season, episode := *req.SeasonNumber, req.EpisodeNumber
		body.Type = "tv"
		body.Season = &season
		body.Episode = &episode
	case ItemKindMovie:
		body.Type = "movie"
	default:
		return ReportResult{}, fmt.Errorf("%w: unsupported item kind", ErrUnsubmittable)
	}

	// Exactly the ID NewTarget chose goes out, so a report cannot address a
	// different episode than the markers on screen did.
	rawID := target.ID
	switch target.Param {
	case "tvdb_id":
		body.TVDBID = parsedFlagID(rawID)
	case "tmdb_id":
		body.TMDBID = parsedFlagID(rawID)
	case "imdb_id":
		body.IMDBID = &rawID
	}

	if !p.client.HasAPIKey() {
		return ReportResult{}, ErrReportingUnconfigured
	}

	resp, err := p.client.FlagVote(ctx, body)
	var conflict *FlagConflictError
	if errors.As(err, &conflict) {
		return ReportResult{Outcome: ReportOutcomeAlreadyReported, Detail: conflict.Message}, nil
	}
	if err != nil {
		return ReportResult{}, err
	}

	detail := "Thanks — TheIntroDB will review this segment."
	if resp != nil && strings.TrimSpace(resp.Message) != "" {
		detail = resp.Message
	}
	return ReportResult{Outcome: ReportOutcomeReported, Detail: detail}, nil
}

func refused(reason, detail string) ReportResult {
	return ReportResult{Outcome: ReportOutcomeRefused, Reason: reason, Detail: detail}
}

// parsedFlagID is parsedID for the flag body, whose fields are plain ints.
func parsedFlagID(value string) *int {
	id, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return nil
	}
	return &id
}
