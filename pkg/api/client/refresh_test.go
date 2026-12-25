package client

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestUntilRefreshed_KeepsALongerDeadline(t *testing.T) {
	for timeout, want := range map[time.Duration]time.Duration{time.Second: minRefreshTime, time.Hour: time.Hour} {
		parent, cancelParent := context.WithTimeout(context.Background(), timeout)
		ctx, cancel := untilRefreshed(parent)
		end, _ := ctx.Deadline()
		assert.WithinDuration(t, time.Now().Add(want), end, time.Second)
		cancel()
		cancelParent()
	}
}
