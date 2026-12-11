package bot

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCallWithTimeout(t *testing.T) {
	require.NoError(t, callWithTimeout(time.Second, func() error {
		return nil
	}))

	sentinel := errors.New("boom")
	require.ErrorIs(t, callWithTimeout(time.Second, func() error {
		return sentinel
	}), sentinel)

	release := make(chan struct{})
	defer close(release)
	err := callWithTimeout(20*time.Millisecond, func() error {
		<-release
		return nil
	})
	require.ErrorIs(t, err, errSessionOpTimeout)
}
