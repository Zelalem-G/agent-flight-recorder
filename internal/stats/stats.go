// Package stats summarizes a recorded session: counts, latency, sizes and
// the token usage the providers reported.
package stats

import (
	"regexp"
	"slices"
	"strings"

	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

// Report is the summary of one session. The JSON names are part of the
// --json contract.
type Report struct {
	Requests      int          `json:"requests"`
	Status        StatusCounts `json:"status"`
	Incomplete    Incomplete   `json:"incomplete"`
	Streamed      int          `json:"streamed"`
	NonStreamed   int          `json:"non_streamed"`
	Latency       Distribution `json:"latency_ms"`
	TTFB          Distribution `json:"ttfb_ms"` // streamed interactions only
	RequestBytes  int64        `json:"request_bytes"`
	ResponseBytes int64        `json:"response_bytes"`
	Tokens        Tokens       `json:"tokens"`
}

// StatusCounts counts responses by status class.
type StatusCounts struct {
	S2xx  int `json:"2xx"`
	S3xx  int `json:"3xx"`
	S4xx  int `json:"4xx"`
	S5xx  int `json:"5xx"`
	Other int `json:"other"`
}

// Incomplete counts interactions that were cut short. One interaction can
// have several reasons, so the reasons can add up to more than the total.
type Incomplete struct {
	Total    int            `json:"total"`
	ByReason map[string]int `json:"by_reason"`
}

// MinForPercentiles is the smallest sample that gets percentiles. Below it,
// the values themselves say more than a p95 would.
const MinForPercentiles = 5

// Distribution describes a set of durations in ms: either the percentiles
// and the maximum, or, for a small set, the sorted values. The other half
// is null.
type Distribution struct {
	Count  int     `json:"count"`
	P50    *int64  `json:"p50"`
	P95    *int64  `json:"p95"`
	Max    *int64  `json:"max"`
	Values []int64 `json:"values"`
}

// Tokens adds up the usage reported by the responses. The sums are null when
// no response reported any: unknown is not zero.
type Tokens struct {
	Known   int    `json:"known"`   // interactions whose response reports usage
	Unknown int    `json:"unknown"` // interactions whose response does not
	Input   *int64 `json:"input"`
	Output  *int64 `json:"output"`
	Total   *int64 `json:"total"`
}

// Collector builds a Report from interactions added one at a time, so a
// session's bodies never have to be in memory together.
type Collector struct {
	r       Report
	latency []int64
	ttfb    []int64
	usage   Usage
}

// identifier matches a recorded incomplete reason, as opposed to the pieces
// of a panic message that happened to contain commas.
var identifier = regexp.MustCompile(`^[a-z_]+$`)

// Add counts one interaction.
func (c *Collector) Add(ix *store.Interaction) {
	r := &c.r
	r.Requests++
	switch ix.Status / 100 {
	case 2:
		r.Status.S2xx++
	case 3:
		r.Status.S3xx++
	case 4:
		r.Status.S4xx++
	case 5:
		r.Status.S5xx++
	default:
		r.Status.Other++
	}
	if !ix.Complete {
		r.Incomplete.Total++
		if r.Incomplete.ByReason == nil {
			r.Incomplete.ByReason = map[string]int{}
		}
		for _, reason := range strings.Split(ix.IncompleteReason, ",") {
			if strings.HasPrefix(reason, "panic:") {
				r.Incomplete.ByReason["panic"]++
			} else if identifier.MatchString(reason) {
				r.Incomplete.ByReason[reason]++
			}
		}
	}
	c.latency = append(c.latency, ix.Duration.Milliseconds())
	if ix.Streamed {
		r.Streamed++
		if ix.TTFBMs >= 0 {
			c.ttfb = append(c.ttfb, ix.TTFBMs)
		}
	} else {
		r.NonStreamed++
	}
	r.RequestBytes += int64(len(ix.RequestBody))
	r.ResponseBytes += int64(len(ix.ResponseBody))
	if u, ok := UsageOf(ix); ok {
		r.Tokens.Known++
		c.usage.Input += u.Input
		c.usage.Output += u.Output
		c.usage.Total += u.Total
	} else {
		r.Tokens.Unknown++
	}
}

// Report returns the summary of everything added so far.
func (c *Collector) Report() Report {
	r := c.r
	if r.Incomplete.ByReason == nil {
		r.Incomplete.ByReason = map[string]int{} // {} in JSON, not null
	}
	r.Latency, r.TTFB = distribution(c.latency), distribution(c.ttfb)
	if r.Tokens.Known > 0 {
		u := c.usage
		r.Tokens.Input, r.Tokens.Output, r.Tokens.Total = &u.Input, &u.Output, &u.Total
	}
	return r
}

func distribution(values []int64) Distribution {
	sorted := append([]int64{}, values...)
	slices.Sort(sorted)
	d := Distribution{Count: len(sorted)}
	if len(sorted) < MinForPercentiles {
		d.Values = sorted
		return d
	}
	p50, p95 := nearestRank(sorted, 50), nearestRank(sorted, 95)
	d.P50, d.P95, d.Max = &p50, &p95, &sorted[len(sorted)-1]
	return d
}

// nearestRank returns the smallest value with at least p percent of the
// values at or below it. It is always one of the values.
func nearestRank(sorted []int64, p int) int64 {
	rank := (p*len(sorted) + 99) / 100 // p/100 * n, rounded up
	return sorted[rank-1]
}
