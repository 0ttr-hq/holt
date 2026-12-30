package cloud

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// QuotaError describes a Holt Cloud plan or quota limit error and formats a
// clean three-part CLI message (Limit reached, Usage, Upgrade).
type QuotaError struct {
	StatusCode int    `json:"status_code"`
	Reason     string `json:"reason"`
	Plan       string `json:"plan"`
	Resource   string `json:"resource"`
	Used       *int64 `json:"used,omitempty"`
	Limit      *int64 `json:"limit,omitempty"`
	UsageText  string `json:"usage"`
	UpgradeURL string `json:"upgrade_url"`
	RawError   string `json:"error,omitempty"`
}

// FormatThreePart renders the quota error as a plain-text three-part CLI
// message with clearly separated Limit reached, Usage, and Upgrade lines.
func (e *QuotaError) FormatThreePart() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf(
		"Limit reached: %s\nUsage: %s\nUpgrade: %s",
		e.Reason,
		e.UsageText,
		e.UpgradeURL,
	)
}

// Error implements the error interface using the three-part CLI message.
func (e *QuotaError) Error() string {
	return e.FormatThreePart()
}

// AsQuotaError extracts a *QuotaError from err if present.
func AsQuotaError(err error) (*QuotaError, bool) {
	var qerr *QuotaError
	if errors.As(err, &qerr) && qerr != nil {
		return qerr, true
	}
	return nil, false
}

type quotaResponsePayload struct {
	Error      string `json:"error"`
	Message    string `json:"message"`
	Plan       string `json:"plan"`
	Resource   string `json:"resource"`
	Used       *int64 `json:"used"`
	Usage      *int64 `json:"usage"`
	Limit      *int64 `json:"limit"`
	UpgradeURL string `json:"upgrade_url"`
}

var (
	reLimitOfResource = regexp.MustCompile(`(?i)\blimit\s+of\s+(\d+)\s+([a-z][a-z0-9_-]*)\b`)
	reOnThePlan       = regexp.MustCompile(`(?i)\bon\s+the\s+([a-z0-9][a-z0-9 _-]{0,31}?)\s+plan\b`)
	reRatioUsage      = regexp.MustCompile(`\b(\d+)\s*/\s*(\d+)\b`)
)

func parseHeaderInt64(headers http.Header, key string) *int64 {
	if headers == nil {
		return nil
	}
	raw := strings.TrimSpace(headers.Get(key))
	if raw == "" {
		return nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil
	}
	return &v
}

func isPlanLimitForbidden(headers http.Header, rawMsg string, payload quotaResponsePayload) bool {
	if payload.Plan != "" || payload.Limit != nil || payload.UpgradeURL != "" || payload.Resource != "" {
		return true
	}
	if headers != nil {
		if strings.TrimSpace(headers.Get("X-Holt-Limit")) != "" ||
			strings.TrimSpace(headers.Get("X-Holt-Upgrade-URL")) != "" ||
			strings.TrimSpace(headers.Get("X-Holt-Plan")) != "" {
			return true
		}
	}
	lower := strings.ToLower(rawMsg)
	for _, needle := range []string{
		"plan limit",
		"free plan",
		"quota",
		"limit reached",
		"limit exceeded",
		"storage limit",
		"memory limit",
		"upgrade",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func inferResource(rawMsg string) string {
	lower := strings.ToLower(rawMsg)
	switch {
	case strings.Contains(lower, "storage"):
		return "storage"
	case strings.Contains(lower, "request"):
		return "requests"
	case strings.Contains(lower, "memor"):
		return "memories"
	default:
		return "memories"
	}
}

func sanitizeReasonText(raw string) string {
	cleaned := strings.ReplaceAll(raw, "\u2014", "-")
	cleaned = strings.ReplaceAll(cleaned, "\u2013", "-")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	return strings.TrimSpace(cleaned)
}

func cleanLimitReason(rawMsg, plan, resource string, limit *int64) string {
	trimmed := sanitizeReasonText(rawMsg)
	if trimmed != "" {
		// Strip trailing "; delete memories or upgrade" so Upgrade line stays distinct.
		if idx := strings.Index(strings.ToLower(trimmed), "; delete memories or upgrade"); idx > 0 {
			trimmed = strings.TrimSpace(trimmed[:idx])
		}
		if idx := strings.Index(strings.ToLower(trimmed), "; upgrade"); idx > 0 {
			trimmed = strings.TrimSpace(trimmed[:idx])
		}
		if trimmed != "" {
			return trimmed
		}
	}
	if limit != nil && *limit > 0 {
		return fmt.Sprintf("limit of %d %s reached on the %s plan", *limit, resource, plan)
	}
	return fmt.Sprintf("%s limit reached on the %s plan", resource, plan)
}

// ParseQuotaError detects whether an HTTP error response from Holt Cloud
// represents a free-tier or plan quota limit (402, 429, or plan-limit 403).
// It returns nil when the response is not a quota error.
func ParseQuotaError(
	statusCode int,
	headers http.Header,
	body []byte,
	cloudURL string,
	localUploaded, localAttempted int,
) *QuotaError {
	if statusCode != http.StatusPaymentRequired &&
		statusCode != http.StatusTooManyRequests &&
		statusCode != http.StatusForbidden {
		return nil
	}

	var payload quotaResponsePayload
	_ = json.Unmarshal(body, &payload)

	rawMsg := strings.TrimSpace(payload.Error)
	if rawMsg == "" {
		rawMsg = strings.TrimSpace(payload.Message)
	}
	if rawMsg == "" {
		rawMsg = strings.TrimSpace(string(body))
	}

	if statusCode == http.StatusForbidden && !isPlanLimitForbidden(headers, rawMsg, payload) {
		return nil
	}

	plan := strings.TrimSpace(payload.Plan)
	if plan == "" && headers != nil {
		plan = strings.TrimSpace(headers.Get("X-Holt-Plan"))
	}
	if plan == "" {
		if m := reOnThePlan.FindStringSubmatch(rawMsg); len(m) == 2 {
			plan = strings.TrimSpace(m[1])
		}
	}
	if plan == "" {
		plan = "Free"
	}

	resource := strings.TrimSpace(payload.Resource)
	used := payload.Used
	if used == nil {
		used = payload.Usage
	}
	if used == nil {
		used = parseHeaderInt64(headers, "X-Holt-Usage")
	}

	limit := payload.Limit
	if limit == nil {
		limit = parseHeaderInt64(headers, "X-Holt-Limit")
	}

	if m := reLimitOfResource.FindStringSubmatch(rawMsg); len(m) == 3 {
		if limit == nil {
			if parsed, err := strconv.ParseInt(m[1], 10, 64); err == nil {
				limit = &parsed
			}
		}
		if resource == "" {
			resource = strings.ToLower(strings.TrimSpace(m[2]))
		}
	}

	if used == nil || limit == nil {
		if m := reRatioUsage.FindStringSubmatch(rawMsg); len(m) == 3 {
			if used == nil {
				if parsed, err := strconv.ParseInt(m[1], 10, 64); err == nil {
					used = &parsed
				}
			}
			if limit == nil {
				if parsed, err := strconv.ParseInt(m[2], 10, 64); err == nil {
					limit = &parsed
				}
			}
		}
	}

	if resource == "" {
		resource = inferResource(rawMsg)
	}

	// If the server reported "limit of N <resource> reached" without an explicit
	// used counter, usage has reached the stated limit.
	if used == nil && limit != nil && strings.Contains(strings.ToLower(rawMsg), "reached") {
		val := *limit
		used = &val
	}

	explicitUpgrade := strings.TrimSpace(payload.UpgradeURL)
	if explicitUpgrade == "" && headers != nil {
		explicitUpgrade = strings.TrimSpace(headers.Get("X-Holt-Upgrade-URL"))
	}
	upgradeURL := UpgradeURLForCloud(cloudURL, explicitUpgrade)

	reason := cleanLimitReason(rawMsg, plan, resource, limit)

	var usageText string
	switch {
	case used != nil && limit != nil:
		usageText = fmt.Sprintf("%d/%d %s on the %s plan", *used, *limit, resource, plan)
	case limit != nil && localAttempted > 0:
		usageText = fmt.Sprintf("%d uploaded of %d local memories (limit %d %s on the %s plan)", localUploaded, localAttempted, *limit, resource, plan)
	case limit != nil:
		usageText = fmt.Sprintf("limit %d %s reached on the %s plan", *limit, resource, plan)
	case used != nil:
		usageText = fmt.Sprintf("%d %s used on the %s plan", *used, resource, plan)
	case localAttempted > 0:
		usageText = fmt.Sprintf("%d/%d local memories uploaded before hitting the %s limit on the %s plan", localUploaded, localAttempted, resource, plan)
	default:
		usageText = fmt.Sprintf("%s limit reached on the %s plan", resource, plan)
	}

	return &QuotaError{
		StatusCode: statusCode,
		Reason:     reason,
		Plan:       plan,
		Resource:   resource,
		Used:       used,
		Limit:      limit,
		UsageText:  usageText,
		UpgradeURL: upgradeURL,
		RawError:   sanitizeReasonText(rawMsg),
	}
}
