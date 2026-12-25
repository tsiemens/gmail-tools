package api

import (
	"errors"
	"net/http"
	"time"

	"google.golang.org/api/googleapi"
)

const maxRateLimitAttempts = 4

var (
	rateLimitRetryDelay = time.Second
	rateLimitSleep      = time.Sleep
)

func isRateLimitError(err error) bool {
	var apiErr *googleapi.Error
	return errors.As(err, &apiErr) && apiErr.Code == http.StatusTooManyRequests
}

// retryRateLimited repeats an idempotent request after Gmail rate-limits it.
func retryRateLimited(fn func() error) error {
	var err error
	for attempt := 1; attempt <= maxRateLimitAttempts; attempt++ {
		err = fn()
		if !isRateLimitError(err) {
			return err
		}
		if attempt < maxRateLimitAttempts {
			rateLimitSleep(rateLimitRetryDelay)
		}
	}
	return err
}
