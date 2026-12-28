package domain

import "example.test/forbidden/internal/modules/layer/application"

// A domain package importing its own application layer breaks the layer direction.
const D = application.A
