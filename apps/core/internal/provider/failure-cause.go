package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"
)

// Failure causes form a closed set that clients may show. They are derived
// only from the HTTP status, error types and the provider's structured error
// code, never from message text, so they carry no keys, tokens or URLs.
const (
	CauseRateLimited      = "rate_limited"
	CauseQuota            = "quota_exhausted"
	CauseAuth             = "auth_failed"
	CauseModelUnavailable = "model_unavailable"
	CauseBadRequest       = "bad_request"
	CauseContextLength    = "context_too_long"
	CauseUpstream         = "upstream_error"
	CauseTimeout          = "timeout"
	CauseNetwork          = "network"
	CauseStream           = "stream_error"
)

// modelStreamError reports structured errors inside a successful HTTP stream.
type modelStreamError struct {
	Message string `json:"message"`
	Code    string `json:"code"`
	Type    string `json:"type"`
}

func (e *modelStreamError) Error() string { return e.Message }

func codedModelCause(code string) string {
	switch code {
	case "insufficient_quota", "billing_hard_limit_reached":
		return CauseQuota
	case "authentication_error", "permission_error", "invalid_api_key":
		return CauseAuth
	case "context_length_exceeded":
		return CauseContextLength
	case "model_not_found", "not_found_error":
		return CauseModelUnavailable
	case "invalid_request_error", "invalid_prompt", "invalid_parameter", "invalid_arguments":
		return CauseBadRequest
	case "rate_limit_error", "rate_limit_exceeded":
		return CauseRateLimited
	case "overloaded_error", "server_error":
		return CauseUpstream
	}
	return ""
}

// FailureCause classifies a failed model call. status is the upstream HTTP
// status when the provider answered, else 0.
func FailureCause(err error) (cause string, status int) {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		code := apiErrorCode(apiErr.Body)
		switch {
		case apiErr.Status == 401 || apiErr.Status == 403:
			return CauseAuth, apiErr.Status
		case codedModelCause(code) == CauseQuota || apiErr.Status == 402:
			return CauseQuota, apiErr.Status
		case code == "context_length_exceeded" || apiErr.Status == 413:
			return CauseContextLength, apiErr.Status
		case code == "model_not_found" || apiErr.Status == 404:
			return CauseModelUnavailable, apiErr.Status
		case apiErr.Status == 429:
			return CauseRateLimited, apiErr.Status
		case apiErr.Status == 408 || apiErr.Status == 504:
			return CauseTimeout, apiErr.Status
		case apiErr.Status >= 500:
			return CauseUpstream, apiErr.Status
		default:
			return CauseBadRequest, apiErr.Status
		}
	}
	if errors.Is(err, errResponsesToolArguments) {
		return CauseBadRequest, 0
	}
	var streamErr *modelStreamError
	if errors.As(err, &streamErr) {
		if cause := codedModelCause(streamErr.Code); cause != "" {
			return cause, 0
		}
		if cause := codedModelCause(streamErr.Type); cause != "" {
			return cause, 0
		}
	}
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout():
		return CauseTimeout, 0
	case errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.As(err, &netErr):
		return CauseNetwork, 0
	default:
		return CauseStream, 0
	}
}

// apiErrorCode reads {"error":{"code"|"type":...}} and keeps only short
// identifier-like values, so an unexpected body cannot leak through it.
func apiErrorCode(body string) string {
	var v struct {
		Error struct {
			Code json.RawMessage `json:"code"`
			Type string          `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &v) != nil {
		return ""
	}
	var code string
	if json.Unmarshal(v.Error.Code, &code) != nil || code == "" {
		code = v.Error.Type
	}
	if len(code) > 64 || strings.Trim(code, "abcdefghijklmnopqrstuvwxyz_") != "" {
		return ""
	}
	return code
}
