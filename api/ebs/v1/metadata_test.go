package v1

import (
	"testing"
	"time"
)

func TestParseJobRetentionPeriod(t *testing.T) {
	for value, hours := range map[string]time.Duration{
		"1h": 1, "24h": 24, "1d": 24, "30d": 720, "106751d": 106751 * 24, "2562047h": 2562047,
	} {
		if got, err := ParseJobRetentionPeriod(value); err != nil || got != hours*time.Hour {
			t.Errorf("ParseJobRetentionPeriod(%q) = %v, %v", value, got, err)
		}
	}
	for _, value := range []string{
		"", "d", "0d", "0h", "01d", "01h", "+1d", "-1d", "1.5h", "1d2h", "1m", "1D", "1H", "1", " 1d", "1d ",
		"106752d", "2562048h", "18446744073709551616d",
	} {
		if _, err := ParseJobRetentionPeriod(value); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
}
