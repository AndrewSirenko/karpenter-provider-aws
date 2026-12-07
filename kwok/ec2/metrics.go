/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ec2

import (
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/samber/lo"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// CallsTotal counts the EC2 calls KWOK fakes. They never reach AWS, so aws_sdk_go_request_total doesn't see them.
var CallsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "kwok",
	Subsystem: "ec2",
	Name:      "calls_total",
	Help:      "EC2 calls answered by the KWOK fake, by action and whether the call was a dry run.",
}, []string{"action", "dry_run"})

// MaxCallsPerSecond is the most non-dry-run calls of an action seen in any one-second window since the process
// started, so a benchmark can check a client-side rate limit without call timestamps.
var MaxCallsPerSecond = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: "kwok",
	Subsystem: "ec2",
	Name:      "max_calls_per_second",
	Help:      "The most non-dry-run calls of an action answered by the KWOK fake in any one-second window.",
}, []string{"action"})

// FleetErrorsTotal counts the CreateFleet errors KWOK returns, such as ReservationCapacityExceeded for a full reservation.
var FleetErrorsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "kwok",
	Subsystem: "ec2",
	Name:      "fleet_errors_total",
	Help:      "CreateFleet errors returned by the KWOK fake, by error code.",
}, []string{"code"})

func init() {
	crmetrics.Registry.MustRegister(CallsTotal, MaxCallsPerSecond, FleetErrorsTotal)
}

// callWindows tracks the recent calls per action for MaxCallsPerSecond.
type callWindows struct {
	mu      sync.Mutex
	windows map[string][]time.Time
	maxima  map[string]int
}

func (c *Client) count(action string, dryRun *bool) {
	CallsTotal.WithLabelValues(action, strconv.FormatBool(lo.FromPtr(dryRun))).Inc()
	if lo.FromPtr(dryRun) {
		return
	}
	now := time.Now()
	if c.clock != nil {
		now = c.clock.Now()
	}
	w := &c.callWindows
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.windows == nil {
		w.windows, w.maxima = map[string][]time.Time{}, map[string]int{}
	}
	cutoff := now.Add(-time.Second)
	w.windows[action] = append(lo.Filter(w.windows[action], func(t time.Time, _ int) bool { return t.After(cutoff) }), now)
	if n := len(w.windows[action]); n > w.maxima[action] {
		w.maxima[action] = n
		MaxCallsPerSecond.WithLabelValues(action).Set(float64(n))
	}
}
