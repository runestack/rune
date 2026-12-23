package dataplane

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestDeniedLog(t *testing.T) {
	var d deniedLog
	now := time.Now()
	assert.True(t, d.allow("a", now))
	assert.False(t, d.allow("a", now.Add(59*time.Second)), "the same source again")
	assert.True(t, d.allow("b", now), "another source")

	lines := 0
	for i := range 1000 {
		if d.allow(strconv.Itoa(i), now) {
			lines++
		}
	}
	assert.Equal(t, deniedLogMax-2, lines, "a flood of forged sources")
	assert.True(t, d.allow("a", now.Add(time.Minute)), "a minute later")
}
