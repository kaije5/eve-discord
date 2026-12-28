// Package jobs holds what the job system shares between its adapters: the work queues, the Redis
// key layout and (in the files that follow) the retry policy and the engine. It knows no
// database and no Redis client; pgstore and redisq adapt it to them through narrow interfaces the
// engine declares itself.
package jobs

// Queue is a work queue, named as in contracts/messages/registry.json.
type Queue string

// The queues. The order is the Rust order and is what loops over every queue use.
const (
	MarketOrders   Queue = "MarketOrders"
	MarketHistory  Queue = "MarketHistory"
	AlertsEvaluate Queue = "AlertsEvaluate"
	Notifications  Queue = "Notifications"
	AuthRefresh    Queue = "AuthRefresh"
	StaticData     Queue = "StaticData"
	Maintenance    Queue = "Maintenance"
)

// AllQueues lists every queue.
var AllQueues = []Queue{MarketOrders, MarketHistory, AlertsEvaluate, Notifications, AuthRefresh, StaticData, Maintenance}

var suffixes = map[Queue]string{
	MarketOrders:   "jobs:market:orders",
	MarketHistory:  "jobs:market:history",
	AlertsEvaluate: "jobs:alerts:evaluate",
	Notifications:  "jobs:notifications",
	AuthRefresh:    "jobs:auth:refresh",
	StaticData:     "jobs:static-data",
	Maintenance:    "jobs:maintenance",
}

// Suffix is the stream name below the Redis namespace, and the value stored in the outbox's
// queue column.
func (q Queue) Suffix() string { return suffixes[q] }

// QueueByName finds a queue by its registry name.
func QueueByName(name string) (Queue, bool) {
	q := Queue(name)
	_, ok := suffixes[q]
	return q, ok
}

// QueueBySuffix finds a queue by its stream name.
func QueueBySuffix(suffix string) (Queue, bool) {
	for _, q := range AllQueues {
		if suffixes[q] == suffix {
			return q, true
		}
	}
	return "", false
}
