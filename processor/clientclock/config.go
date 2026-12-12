package clientclock

import (
	"errors"
	"time"

	"go.opentelemetry.io/collector/component"
)

// defaultMaxOffset is how far a client's clock may be from the collector's
// and still be corrected. It is above the shipped MAX_PAST_AGE (48h), so a
// device slow enough to have its data dropped as too old is corrected
// instead.
const defaultMaxOffset = 7 * 24 * time.Hour

// Config is the YAML shape of the processor.
type Config struct {
	// MaxOffset is the largest difference, either way, between the client's
	// stated time and the collector's that is corrected. Beyond it the
	// header is ignored and the request counted as out_of_bounds. Zero
	// corrects nothing: every request carrying the header is then counted
	// as out_of_bounds.
	MaxOffset time.Duration `mapstructure:"max_offset"`

	// prevent unkeyed literal initialization
	_ struct{}
}

var _ component.Config = (*Config)(nil)

// ErrNegativeMaxOffset is returned by Validate when max_offset is negative.
var ErrNegativeMaxOffset = errors.New("max_offset must not be negative")

// Validate fails fast on a bound that could never be met.
func (c *Config) Validate() error {
	if c.MaxOffset < 0 {
		return ErrNegativeMaxOffset
	}
	return nil
}

func createDefaultConfig() component.Config {
	return &Config{MaxOffset: defaultMaxOffset}
}
