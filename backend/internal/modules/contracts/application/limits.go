package application

// Limits of the console.
const (
	// MaxManual is how many manual entries one workspace may hold.
	MaxManual = 200
	// MaxItems is how many item lines one manual exchange may list.
	MaxItems = 100
	// MaxTitle is the longest title, in characters.
	MaxTitle = 80
	// maxQuantity is a typo guard on one item line, far above any contract.
	maxQuantity = 1_000_000_000_000
)
