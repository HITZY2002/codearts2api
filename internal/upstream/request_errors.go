package upstream

import (
	"errors"
	"strings"
)

// IsRequestParamError identifies measured request validation failures, whether
// returned as HTTP errors or embedded in an SSE stream. They must not penalize
// accounts. Keep this list specific: auth, queue, model and server failures have
// separate recovery policies.
func IsRequestParamError(err error) bool {
	var apiErr *ApiError
	var streamErr *UpstreamError
	switch {
	case errors.As(err, &apiErr):
		return isRequestParamMessage(apiErr.Message)
	case errors.As(err, &streamErr):
		return isRequestParamMessage(streamErr.Code + " " + streamErr.Msg)
	default:
		return false
	}
}

func isRequestParamMessage(message string) bool {
	low := strings.ToLower(message)
	return strings.Contains(low, "inferhub.001001005") ||
		strings.Contains(low, "request param is invalid") ||
		strings.Contains(low, "inferhub.001001014") ||
		strings.Contains(low, "tool type is invalid") ||
		strings.Contains(low, "inferhub.001001017") ||
		strings.Contains(low, "length over limit") ||
		strings.Contains(low, "inferhub.001001028") ||
		strings.Contains(low, "top_p cannot be zero")
}
