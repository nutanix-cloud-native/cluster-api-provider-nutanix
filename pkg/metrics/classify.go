/*
Copyright 2026 Nutanix

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package metrics

import (
	"errors"
	"strconv"

	"github.com/nutanix-cloud-native/prism-go-client/converged"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/services"
)

const (
	ClassRateLimit       = "rate_limit"
	ClassInternal        = "internal"
	ClassNotFound        = "not_found"
	ClassUnauthenticated = "unauthenticated"
	ClassUnauthorized    = "unauthorized"
	ClassClient          = "client"
	ClassTransport       = "transport"
	ClassTaskFailed      = "task_failed"
	ClassValidation      = "validation"
	ClassK8sAPI          = "k8s_api"
)

// Classify returns the closed Prometheus class and http_status for err.
// It describes what failed. It does not decide retry. Callers pass terminal
// separately, and only after they set FailureReason.
func Classify(err error) (class, httpStatus string) {
	if err == nil {
		return ClassTransport, HTTPStatusNone
	}
	// A Kubernetes 409 must not be reported as a Prism 409.
	if isKubernetesAPIError(err) {
		return ClassK8sAPI, HTTPStatusNone
	}
	if services.IsTerminalError(err) {
		return ClassValidation, HTTPStatusNone
	}

	status := httpStatusFromAPIError(err)
	switch {
	case converged.IsRateLimit(err):
		return ClassRateLimit, statusOr(status, "429")
	case converged.IsInternal(err):
		return ClassInternal, statusOr(status, "500")
	}

	var taskErr *converged.TaskFailedError
	if errors.As(err, &taskErr) || errors.Is(err, converged.ErrTaskFailed) {
		// The task API returned the task. HTTP status is not a property of the task result.
		return ClassTaskFailed, HTTPStatusNone
	}
	if converged.IsNotFound(err) {
		return ClassNotFound, statusOr(status, "404")
	}
	if status == "401" {
		return ClassUnauthenticated, status
	}
	if status == "403" {
		return ClassUnauthorized, status
	}

	var apiErr *converged.APIError
	if errors.As(err, &apiErr) {
		return ClassClient, statusOr(status, HTTPStatusNone)
	}
	return ClassTransport, HTTPStatusNone
}

func isKubernetesAPIError(err error) bool {
	return apierrors.IsNotFound(err) ||
		apierrors.IsAlreadyExists(err) ||
		apierrors.IsConflict(err) ||
		apierrors.IsInvalid(err) ||
		apierrors.IsBadRequest(err) ||
		apierrors.IsUnauthorized(err) ||
		apierrors.IsForbidden(err) ||
		apierrors.IsTimeout(err) ||
		apierrors.IsServerTimeout(err) ||
		apierrors.IsServiceUnavailable(err) ||
		apierrors.IsTooManyRequests(err) ||
		apierrors.IsInternalError(err)
}

func httpStatusFromAPIError(err error) string {
	var apiErr *converged.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode == 0 {
		return ""
	}
	return normalizeHTTPStatus(apiErr.StatusCode)
}

func statusOr(status, fallback string) string {
	if status == "" {
		return fallback
	}
	return status
}

func normalizeHTTPStatus(code int) string {
	switch code {
	case 400, 401, 403, 404, 408, 409, 412, 428, 429, 500, 502, 503, 504:
		return strconv.Itoa(code)
	default:
		if code > 0 {
			return "other"
		}
		return HTTPStatusNone
	}
}
