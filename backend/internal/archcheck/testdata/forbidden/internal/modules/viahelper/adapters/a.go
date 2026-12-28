package adapters

import "example.test/forbidden/internal/glue"

// Reaches a sibling module through a helper package.
const X = glue.G
