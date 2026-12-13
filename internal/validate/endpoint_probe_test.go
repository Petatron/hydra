package validate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The endpoint's probes get a first window long enough to outlast a stale
// neighbour entry, then a fresh attempt; every other probe keeps probeTimeout
// (PET-86).
func TestEndpointProbeHasItsOwnWindow(t *testing.T) {
	l := newLab(t)
	l.run(t, parse(t, siteYAML))
	endpoint := []time.Duration{endpointFirstWindow, probeTimeout}
	for _, k := range []string{"192.168.15.40:6443", "192.168.15.40:22"} {
		if got := l.host.windows[k]; fmt.Sprint(got) != fmt.Sprint(endpoint) {
			t.Errorf("%s probed with %v, want %v", k, got, endpoint)
		}
	}
	others := 0
	for k, ws := range l.host.windows {
		if strings.HasPrefix(k, "192.168.15.40:") {
			continue
		}
		for _, w := range ws {
			others++
			if w != probeTimeout {
				t.Errorf("%s probed with %v, want %v", k, w, probeTimeout)
			}
		}
	}
	if others == 0 {
		t.Fatal("no other probe ran; the test proves nothing")
	}
	if endpointFirstWindow <= 8*time.Second {
		t.Errorf("endpointFirstWindow %v does not outlast a stale entry (delay_first_probe_time 5 s + 3 unicast probes 1 s apart)", endpointFirstWindow)
	}
}

// seqProber answers each host:port from a list, one entry per probe, the
// last repeating; it counts the probes of each host:port.
type seqProber struct {
	mu    sync.Mutex
	seq   map[string][]Outcome
	asked map[string]int
}

func (s *seqProber) Where() string    { return "the node" }
func (s *seqProber) OnThisHost() bool { return false }
func (s *seqProber) TCP(_ context.Context, host string, port int, _ time.Duration) (Outcome, error) {
	k := fmt.Sprintf("%s:%d", host, port)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.asked == nil {
		s.asked = map[string]int{}
	}
	n := s.asked[k]
	s.asked[k]++
	os := s.seq[k]
	if len(os) == 0 {
		return NoAnswer, nil
	}
	if n >= len(os) {
		n = len(os) - 1
	}
	return os[n], nil
}

// A recently freed address: silence while the stale entry is used, then the
// fresh attempt hears the network say no host is there.
func TestEndpointRetryHearsTheNetwork(t *testing.T) {
	p := &seqProber{seq: map[string][]Outcome{
		"10.0.0.40:6443": {NoAnswer, NoHost},
		"10.0.0.40:22":   {NoAnswer, NoHost},
	}}
	ep, err := probeEndpoint(context.Background(), p, "10.0.0.40")
	if err != nil || ep.outcome != NoHost || ep.port != apiServerPort {
		t.Fatalf("got %+v, %v; want no host on %d", ep, err, apiServerPort)
	}
	if r := checkEndpointFree(p, ep, false); r.Status != Pass {
		t.Errorf("checkEndpointFree = %+v, want PASS", r)
	}
}

// A decisive first attempt is not repeated, and silence twice is silence.
func TestEndpointProbeAttempts(t *testing.T) {
	for name, tc := range map[string]struct {
		seq      map[string][]Outcome
		want     Outcome
		wantPort int
		attempts int
	}{
		"in use on the API port":  {map[string][]Outcome{"h:6443": {Open}}, Open, apiServerPort, 1},
		"SSH answers, API silent": {map[string][]Outcome{"h:22": {Refused}}, Refused, sshPort, 1},
		"no host at once":         {map[string][]Outcome{"h:6443": {NoHost}, "h:22": {NoHost}}, NoHost, apiServerPort, 1},
		"silent throughout":       {nil, NoAnswer, 0, 2},
		"no route":                {map[string][]Outcome{"h:6443": {NoRoute}, "h:22": {NoRoute}}, NoRoute, apiServerPort, 1},
	} {
		t.Run(name, func(t *testing.T) {
			p := &seqProber{seq: tc.seq}
			ep, err := probeEndpoint(context.Background(), p, "h")
			if err != nil || ep.outcome != tc.want || ep.port != tc.wantPort {
				t.Fatalf("got %+v, %v; want %v on %d", ep, err, tc.want, tc.wantPort)
			}
			if got := p.asked["h:6443"]; got != tc.attempts {
				t.Errorf("API port probed %d times, want %d", got, tc.attempts)
			}
		})
	}
}

// gatedProber answers each port when told to, or blocks until cancelled.
// returned counts the probes that have returned.
type gatedProber struct {
	answer   map[int]chan probeAnswer
	returned atomic.Int32
}

type probeAnswer struct {
	o   Outcome
	err error
}

func (g *gatedProber) Where() string    { return "the node" }
func (g *gatedProber) OnThisHost() bool { return false }
func (g *gatedProber) TCP(ctx context.Context, _ string, port int, _ time.Duration) (Outcome, error) {
	defer g.returned.Add(1)
	select {
	case a := <-g.answer[port]:
		return a.o, a.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// The ports are probed at once, so the worst case is one window, not two;
// an answer on the API port does not wait for SSH, and the API port's answer
// wins over SSH's whichever arrives first.
func TestEndpointPortsAreProbedAtOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t.Run("API answer does not wait for SSH", func(t *testing.T) {
		g := &gatedProber{answer: map[int]chan probeAnswer{apiServerPort: make(chan probeAnswer, 1), sshPort: make(chan probeAnswer)}}
		g.answer[apiServerPort] <- probeAnswer{o: Open}
		o, port, err := probeFirstDecisive(ctx, g, "h", time.Second, apiServerPort, sshPort)
		if err != nil || o != Open || port != apiServerPort {
			t.Fatalf("got %v %d %v", o, port, err)
		}
		// SSH's probe was cancelled and waited for: none outlives the call.
		if n := g.returned.Load(); n != 2 {
			t.Errorf("%d of 2 probes had returned when probeFirstDecisive did", n)
		}
	})
	t.Run("API answer wins over an earlier SSH one", func(t *testing.T) {
		g := &gatedProber{answer: map[int]chan probeAnswer{apiServerPort: make(chan probeAnswer), sshPort: make(chan probeAnswer)}}
		done := make(chan struct{})
		var o Outcome
		var port int
		var err error
		go func() {
			o, port, err = probeFirstDecisive(ctx, g, "h", time.Second, apiServerPort, sshPort)
			close(done)
		}()
		g.answer[sshPort] <- probeAnswer{o: Refused} // SSH first, and the API port still pending
		select {
		case <-done:
			t.Fatal("returned SSH's answer while the API port was still being probed")
		case <-time.After(50 * time.Millisecond):
		}
		g.answer[apiServerPort] <- probeAnswer{o: NoHost}
		<-done
		if err != nil || o != NoHost || port != apiServerPort {
			t.Fatalf("got %v %d %v; want the API port's answer", o, port, err)
		}
	})
	t.Run("an API probe that observed nothing is an error", func(t *testing.T) {
		g := &gatedProber{answer: map[int]chan probeAnswer{apiServerPort: make(chan probeAnswer, 1), sshPort: make(chan probeAnswer, 1)}}
		g.answer[apiServerPort] <- probeAnswer{err: errors.New("exec failed")}
		g.answer[sshPort] <- probeAnswer{o: Refused}
		if _, _, err := probeFirstDecisive(ctx, g, "h", time.Second, apiServerPort, sshPort); err == nil || !strings.Contains(err.Error(), "h:6443") {
			t.Fatalf("got %v; want the API probe's error", err)
		}
	})
}

// The kind node's timeout(1) takes the probe's own window, rounded up to
// whole seconds.
func TestKindVantageTakesTheWindow(t *testing.T) {
	for window, want := range map[time.Duration]string{
		probeTimeout:            "5",
		endpointFirstWindow:     "9",
		1500 * time.Millisecond: "2",
		0:                       "1", // timeout(1) would take 0 as no limit
		-time.Second:            "1",
	} {
		var args []string
		k := &kindVantage{cluster: "k", run: func(_ context.Context, a ...string) (string, int, error) {
			args = a
			return "", 0, nil
		}}
		if _, err := k.TCP(context.Background(), "10.0.0.1", 6443, window); err != nil {
			t.Fatal(err)
		}
		if args[0] != "timeout" || args[1] != want {
			t.Errorf("window %v: ran %q, want timeout %s", window, args, want)
		}
	}
}

// MaxProbeWait, which the command's help prints, is what a run where nothing
// answers actually waits: every probe that run makes, with the endpoint's two
// ports counted once per attempt since they are probed at once.
func TestMaxProbeWaitIsTheSilentRun(t *testing.T) {
	l := newLab(t)
	l.hv.networks = map[string]bool{"lab-net": true}
	l.host.table = map[string]Outcome{} // nothing answers
	y := strings.Replace(managedYAML, "    bridges: [br0]\n", "    controlPlaneEndpoint: 192.168.15.40\n    bridges: [br0]\n", 1)
	y = strings.Replace(y, "    vipInterface: enp2s0\n", "", 1)
	l.run(t, parse(t, y))
	var total time.Duration
	for k, ws := range l.host.windows {
		if k == "192.168.15.40:22" {
			continue // probed alongside 6443
		}
		for _, w := range ws {
			total += w
		}
	}
	if total != MaxProbeWait {
		t.Errorf("a silent run waits %v (probes %v), but MaxProbeWait is %v", total, l.host.windows, MaxProbeWait)
	}
	if EndpointWorstCase != 14*time.Second || MaxProbeWait != 39*time.Second {
		t.Errorf("bounds moved (endpoint %v, all %v): check the help reads right", EndpointWorstCase, MaxProbeWait)
	}
}

// The caller's own deadline is an error, not silence: as NoAnswer it could
// pass a taken address as free on a reachable network.
func TestHostProbeReportsTheCallersDeadline(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	// TEST-NET-1: never dialled successfully, and the deadline has passed.
	o, err := HostProber().TCP(ctx, "192.0.2.1", 6443, probeTimeout)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, %v; want context.DeadlineExceeded", o, err)
	}
	if _, err := probeEndpoint(ctx, HostProber(), "192.0.2.1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("probeEndpoint: got %v; want context.DeadlineExceeded", err)
	}
}
