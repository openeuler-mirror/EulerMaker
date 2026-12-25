package release

import "time"

type Config struct {
	Timeout       time.Duration
	WorkTTL       time.Duration
	Workers       int
	QueueCapacity int
	PublicKey     string
}
