package brain_test

import (
	"testing"

	"github.com/bukahou/haro/internal/brain"
	"github.com/bukahou/haro/internal/brain/braintest"
)

func TestMemoryConfirmations(t *testing.T) {
	braintest.CheckConfirmationStore(t, func(*testing.T) brain.ConfirmationStore { return brain.NewMemoryConfirmations() })
}
