package application

import (
	"testing"

	"example.test/forbidden/internal/modules/other/domain"
)

// Imports a sibling module only from a test file.
func TestX(t *testing.T) { _ = domain.V }
