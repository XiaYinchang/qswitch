package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"qswitch/internal/buildinfo"
)

// AntigravityQuotaURL is the consumer subscription endpoint on the daily channel.
const AntigravityQuotaURL = "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary"

const (
	AntigravityNativeSource = "antigravity_native"
	AntigravityModelsSource = "antigravity_models"
)

// The service negotiates the Gemini group by product family. The generic
// antigravity/<version> form can yield only the third-party group with HTTP 200.
const antigravityQuotaUserAgent = "antigravity/hub/2.39.0 qswitch/"

// SubscriptionRequired is a quota entitlement decision, independent of
// whether the user's OAuth login can be renewed.
const SubscriptionRequired Class = "subscription_required"

func antigravityNeedsSubscription(body []byte) bool {
	var reply struct {
		Error struct {
			Status  string
			Details []struct{ Reason string }
		}
	}
	if json.Unmarshal(body, &reply) != nil || reply.Error.Status != "PERMISSION_DENIED" {
		return false
	}
	for _, detail := range reply.Error.Details {
		if detail.Reason == "SUBSCRIPTION_REQUIRED" {
			return true
		}
	}
	return false
}

type antigravityQuotaSummary struct {
	Groups []struct {
		Buckets []json.RawMessage `json:"buckets"`
	} `json:"groups"`
}

type antigravityQuotaBucket struct {
	ID                string          `json:"bucketId"`
	Window            string          `json:"window"`
	RemainingFraction *float64        `json:"remainingFraction"`
	RemainingAmount   json.RawMessage `json:"remainingAmount"`
	Disabled          bool            `json:"disabled"`
	ResetTime         string          `json:"resetTime"`
}

// ParseAntigravityQuota accepts either the cloud quota summary or the local
// language-server envelope {"response": ...}. Each model group is constrained
// by every one of its windows; an account is exhausted only if BOTH groups
// are constrained. Paid AI credits are a separate balance and do not change
// this subscription-quota policy.
func ParseAntigravityQuota(status int, body []byte, retryAfter time.Duration) Result {
	return parseAntigravityQuota(status, body, retryAfter, time.Now())
}

func parseAntigravityQuota(status int, body []byte, retryAfter time.Duration, now time.Time) Result {
	r := Result{Class: Unknown, Source: "http"}
	if status == http.StatusForbidden && antigravityNeedsSubscription(body) {
		r.Class = SubscriptionRequired
		r.Authenticated = true
		return r
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		r.Class = Expired
		return r
	}
	if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
		r.Source, r.RetryAfter = "http_throttled", retryAfter
		return r
	}
	if status != http.StatusOK {
		return r
	}
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) != nil || root == nil {
		return r
	}
	for _, field := range []string{"error", "errors", "code"} {
		if _, present := root[field]; present {
			return r
		}
	}
	if response, present := root["response"]; present {
		body = response
		if json.Unmarshal(body, &root) != nil || root == nil {
			return r
		}
		for _, field := range []string{"error", "errors", "code"} {
			if _, present := root[field]; present {
				return r
			}
		}
	}
	var summary antigravityQuotaSummary
	if json.Unmarshal(body, &summary) != nil || summary.Groups == nil {
		return r
	}
	return antigravityWindows(summary, now, "http")
}

// ParseAntigravityUsage uses the structured command only. Its caller must
// establish the account independently before recording the observation.
func ParseAntigravityUsage(body []byte) Result {
	type failure struct{ Error, Errors, Code json.RawMessage }
	valid := func(f failure) bool { return f.Error == nil && f.Errors == nil && f.Code == nil }
	var reply struct {
		failure
		Status  string
		Command struct {
			failure
			Name string
			Data struct {
				failure
				antigravityQuotaSummary
			}
		}
	}
	if json.Unmarshal(body, &reply) != nil || reply.Status != "SUCCESS" || reply.Command.Name != "usage" ||
		!valid(reply.failure) || !valid(reply.Command.failure) || !valid(reply.Command.Data.failure) || reply.Command.Data.Groups == nil {
		return Result{Class: Unknown}
	}
	return antigravityWindows(reply.Command.Data.antigravityQuotaSummary, time.Now(), AntigravityNativeSource)
}

// agy uses snake_case and id in place of bucketId. Preserve missing
// fractions, duplicate IDs and group boundaries for the common validator.
type antigravityUsageBucket struct {
	ID                string          `json:"id"`
	Window            string          `json:"window"`
	RemainingFraction *float64        `json:"remaining_fraction"`
	RemainingAmount   json.RawMessage `json:"remaining_amount"`
	Disabled          bool            `json:"disabled"`
	ResetTime         string          `json:"reset_time"`
}

func antigravityWindows(summary antigravityQuotaSummary, now time.Time, source string) Result {
	r := Result{Class: Unknown, Authenticated: true, Source: source}

	// Keep valid windows from this response even if another value is
	// malformed. A partial response can never authorize a switch.
	buckets := make(map[string]Bucket, 4)
	seen := make(map[string]bool, 4)
	invalid := false
	modelsOnly := len(summary.Groups) == 1 && len(summary.Groups[0].Buckets) > 0
	for _, group := range summary.Groups {
		binding, extra := false, false
		for _, item := range group.Buckets {
			var raw antigravityQuotaBucket
			var err error
			if source == AntigravityNativeSource {
				err = json.Unmarshal(item, (*antigravityUsageBucket)(&raw))
			} else {
				err = json.Unmarshal(item, &raw)
			}
			id := antigravityBucketID(raw.ID)
			modelsOnly = modelsOnly && err == nil && id == "" && raw.ID != "" && raw.Window == "" && raw.RemainingFraction != nil
			if id == "" {
				extra = true
				continue
			}
			binding = true
			if seen[id] {
				delete(buckets, id)
				continue
			}
			seen[id] = true
			if err != nil {
				continue
			}
			if b, ok := raw.bucket(id, now); ok {
				buckets[id] = b
			}
		}
		// Independent credit/model groups do not change subscription limits.
		invalid = invalid || (binding && extra)
	}
	if modelsOnly {
		r.Source = AntigravityModelsSource
		return r
	}
	for _, id := range []string{"gemini_5h", "gemini_weekly", "third_party_5h", "third_party_weekly"} {
		if bucket, ok := buckets[id]; ok {
			r.Buckets = append(r.Buckets, bucket)
		}
	}
	if invalid || len(r.Buckets) != 4 {
		return r
	}
	gemini := antigravityGroup(buckets["gemini_5h"], buckets["gemini_weekly"])
	thirdParty := antigravityGroup(buckets["third_party_5h"], buckets["third_party_weekly"])
	if gemini.unknown || thirdParty.unknown {
		return r
	}
	// The less-used available group determines the account's remaining room.
	// Taking the maximum here would turn one exhausted group into a switch.
	r.UsedPct = math.Min(gemini.used, thirdParty.used)
	r.Class = OK
	if gemini.exhausted && thirdParty.exhausted {
		// Exhaustion is cached until ResetsAt. If either group's blocking
		// window has no reset, that group could recover before the other
		// group's known deadline, so no safe exhaustion lease exists.
		if gemini.recovery == 0 || thirdParty.recovery == 0 {
			r.Class = Unknown
			return r
		}
		r.Class, r.UsedPct = Exhausted, 100
		// All blocking windows of one group must recover, then either group
		// makes the account usable again.
		r.ResetsAt = earlierAntigravityReset(gemini.recovery, thirdParty.recovery)
	} else {
		if r.UsedPct >= 90 {
			r.Class = Soft
		}
		// Refresh any still-usable observation at its earliest known boundary.
		for _, bucket := range r.Buckets {
			r.ResetsAt = earlierAntigravityReset(r.ResetsAt, bucket.ResetsAt)
		}
	}
	return r
}

func (raw antigravityQuotaBucket) bucket(id string, now time.Time) (Bucket, bool) {
	if !strings.HasSuffix(id, "_"+raw.Window) || (raw.Window != "5h" && raw.Window != "weekly") {
		return Bucket{}, false
	}
	b := Bucket{ID: id}
	if raw.Disabled {
		// Disabled windows carry placeholder fractions (both zero and one).
		// Their reset is not a limit boundary for this account.
		b.Class = WindowDisabled
		return b, true
	}
	if raw.RemainingFraction == nil || len(raw.RemainingAmount) != 0 {
		return Bucket{}, false
	}
	remaining := *raw.RemainingFraction
	if math.IsNaN(remaining) || math.IsInf(remaining, 0) || remaining < 0 || remaining > 1 {
		return Bucket{}, false
	}
	if raw.ResetTime != "" {
		t, err := time.Parse(time.RFC3339Nano, raw.ResetTime)
		if err != nil {
			return Bucket{}, false
		}
		// An unused limit can have no running reset timer.
		if !t.Equal(time.Unix(0, 0)) || remaining != 1 {
			if t.Unix() <= now.Unix() {
				return Bucket{}, false
			}
			b.ResetsAt = t.Unix()
		}
	}
	b.UsedPct = (1 - remaining) * 100
	if remaining > 0 && b.UsedPct >= 100 {
		b.UsedPct = math.Nextafter(100, 0)
	}
	return b, true
}

func antigravityBucketID(id string) string {
	switch id {
	case "gemini-5h":
		return "gemini_5h"
	case "gemini-weekly":
		return "gemini_weekly"
	case "3p-5h":
		return "third_party_5h"
	case "3p-weekly":
		return "third_party_weekly"
	}
	return ""
}

type antigravityGroupState struct {
	unknown   bool
	used      float64
	exhausted bool
	recovery  int64
}

func antigravityGroup(short, weekly Bucket) antigravityGroupState {
	// A blocked week suspends the five-hour timer. Only the explicit weekly
	// zero with a future reset proves exhaustion, never the disabled flag.
	if weekly.Class == WindowDisabled || (short.Class == WindowDisabled && (weekly.UsedPct < 100 || weekly.ResetsAt == 0)) {
		return antigravityGroupState{unknown: true}
	}
	var group antigravityGroupState
	unknownReset := false
	for _, bucket := range []Bucket{short, weekly} {
		group.used = math.Max(group.used, bucket.UsedPct)
		if bucket.UsedPct < 100 {
			continue
		}
		group.exhausted = true
		if bucket.ResetsAt == 0 {
			unknownReset = true
		}
		if bucket.ResetsAt > group.recovery {
			group.recovery = bucket.ResetsAt
		}
	}
	if unknownReset {
		group.recovery = 0
	}
	return group
}

func earlierAntigravityReset(a, b int64) int64 {
	if a == 0 || (b != 0 && b < a) {
		return b
	}
	return a
}

// Antigravity reads one account without changing the active desktop or CLI
// identity. The caller refreshes expired OAuth tokens and owns vault writes.
func (h HTTP) Antigravity(ctx context.Context, accessToken, project string) (Result, error) {
	return h.AntigravityAt(ctx, accessToken, project, "https://daily-cloudcode-pa.googleapis.com")
}

// AntigravityAt follows the native backend's origin without allowing it to
// choose an arbitrary destination, API path, port or redirect for OAuth tokens.
func (h HTTP) AntigravityAt(ctx context.Context, accessToken, project, endpoint string) (Result, error) {
	unknown := Result{Class: Unknown, Source: "http"}
	endpoint = strings.TrimSuffix(endpoint, "/")
	switch endpoint {
	case "https://daily-cloudcode-pa.googleapis.com", "https://cloudcode-pa.googleapis.com":
	default:
		return unknown, errors.New("antigravity: unsupported cloud-code endpoint")
	}
	if accessToken == "" {
		return unknown, errors.New("antigravity: missing access token")
	}
	body, err := json.Marshal(struct {
		Project string `json:"project,omitempty"`
	}{Project: project})
	if err != nil {
		return unknown, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/v1internal:retrieveUserQuotaSummary", bytes.NewReader(body))
	if err != nil {
		return unknown, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", antigravityQuotaUserAgent+buildinfo.Version)
	client := *h.client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("antigravity: quota endpoint redirected")
	}
	res, err := client.Do(req)
	if err != nil {
		return unknown, err
	}
	defer res.Body.Close()
	body, err = io.ReadAll(io.LimitReader(res.Body, (1<<20)+1))
	if err != nil {
		return unknown, err
	}
	if len(body) > 1<<20 {
		return unknown, errors.New("antigravity: quota response exceeds size limit")
	}
	return ParseAntigravityQuota(res.StatusCode, body, responseRetryAfter(res)), nil
}
