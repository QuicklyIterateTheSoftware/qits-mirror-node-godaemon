package settings

import (
	"math"
	"math/big"
	"regexp"
	"strings"
	"time"
)

var (
	shortInterval = regexp.MustCompile(`^(\d+)([smhd])$`)
	// isoInterval is what java.time.Duration.parse takes: every part may have a
	// sign, days are 24 hours, and there are no weeks, months or years.
	isoInterval = regexp.MustCompile(`(?i)^([-+]?)P(?:([-+]?\d+)D)?(T(?:([-+]?\d+)H)?(?:([-+]?\d+)M)?(?:([-+]?)(\d+)(?:[.,](\d{0,9}))?S)?)?$`)
	unitSeconds = map[string]int64{"s": 1, "m": 60, "h": 3600, "d": 86400}
)

func (p *parser) interval() time.Duration {
	value := p.optional(InventoryInterval, "")
	if value == "" {
		return DefaultInventoryInterval
	}
	nanos, ok := parseInterval(value)
	if !ok {
		p.refuse(invalid("%s is not a duration such as 6h, 30m or PT6H: %s", InventoryInterval, value))
		return 0
	}
	if nanos.Cmp(big.NewInt(int64(time.Second))) < 0 {
		p.refuse(invalid("%s must be at least a second: %s", InventoryInterval, value))
		return 0
	}
	if !nanos.IsInt64() {
		return math.MaxInt64 // 292 years; Java could count further, no mirror runs as long
	}
	return time.Duration(nanos.Int64())
}

// parseInterval answers nanoseconds, and false for what is no duration or is
// longer than Java's 2^63 seconds.
func parseInterval(value string) (*big.Int, bool) {
	seconds, nanos := new(big.Int), new(big.Int)
	add := func(amount string, unit string) {
		if amount != "" {
			n, _ := new(big.Int).SetString(strings.TrimPrefix(amount, "+"), 10)
			seconds.Add(seconds, n.Mul(n, big.NewInt(unitSeconds[unit])))
		}
	}
	if m := shortInterval.FindStringSubmatch(value); m != nil {
		add(m[1], m[2])
	} else {
		m := isoInterval.FindStringSubmatch(value)
		if m == nil || strings.EqualFold(m[3], "T") || (m[2] == "" && m[3] == "") {
			return nil, false
		}
		add(m[2], "d")
		add(m[4], "h")
		add(m[5], "m")
		if m[7] != "" {
			add(m[6]+m[7], "s")
			nanos.SetString((m[8] + "000000000")[:9], 10)
			if m[6] == "-" {
				nanos.Neg(nanos)
			}
		}
		if m[1] == "-" {
			seconds.Neg(seconds)
			nanos.Neg(nanos)
		}
	}
	if !seconds.IsInt64() {
		return nil, false
	}
	return nanos.Add(nanos, seconds.Mul(seconds, big.NewInt(int64(time.Second)))), true
}
