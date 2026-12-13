package validate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	osexec "os/exec"

	kindcluster "sigs.k8s.io/kind/pkg/cluster"
	"sigs.k8s.io/kind/pkg/cluster/nodeutils"
	kindexec "sigs.k8s.io/kind/pkg/exec"
)

// probeTimeout bounds a connect attempt. It outlasts Linux's ARP resolution
// (mcast_solicit 3 probes, retrans_time 1 s apart), so a free address on a
// network the probe reaches is reported as no host there rather than as
// silence.
const probeTimeout = 5 * time.Second

// endpointFirstWindow bounds the endpoint's first attempt (PET-86). An
// address freed recently can still have a stale neighbour entry: the kernel
// sends to the old MAC, waits delay_first_probe_time (5 s), then sends
// ucast_solicit 3 unicast probes retrans_time 1 s apart before the entry
// fails, about 8 s in. The SYNs sent meanwhile went straight out, so nothing
// is queued to report the failure, and the connect itself only fails when a
// later SYN retransmit resolves afresh: about 14 s measured on kernel 7.0,
// later on kernels without linear SYN timeouts. So the endpoint is not given
// one long window. Its first attempt outlasts the stale entry; if it saw
// silence, a second attempt (probeTimeout) resolves afresh and gets the
// network's answer.
const endpointFirstWindow = 9 * time.Second

// hostVantage probes from this machine.
type hostVantage struct{}

// HostProber probes from this machine.
func HostProber() Prober { return hostVantage{} }

// thisMachine names the host vantage in messages.
const thisMachine = "this machine"

func (hostVantage) Where() string { return thisMachine }

func (hostVantage) OnThisHost() bool { return true }

func (hostVantage) TCP(ctx context.Context, host string, port int, timeout time.Duration) (Outcome, error) {
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err == nil {
		_ = conn.Close()
		return Open, nil
	}
	// The caller's own deadline or cancellation is not an observation of
	// the address: reported as silence, it could pass a taken address as
	// free. Only the dialer's timeout, under a live ctx, is silence.
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	return classify(err)
}

// classify sorts a dial error into what it says about the address.
func classify(err error) (Outcome, error) {
	var ne net.Error
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return Refused, nil
	case errors.Is(err, syscall.EHOSTUNREACH):
		return NoHost, nil
	case errors.Is(err, syscall.ENETUNREACH):
		return NoRoute, nil
	case errors.As(err, &ne) && ne.Timeout():
		return NoAnswer, nil
	}
	return 0, err
}

// kindVantage probes from inside the bootstrap cluster's control-plane node
// container, where Cluster API's controllers run.
type kindVantage struct {
	cluster string
	// run runs a command in the node; exit is its exit status, -1 when it
	// did not run to an exit.
	run func(ctx context.Context, args ...string) (stderr string, exit int, err error)
}

// KindProber returns a prober inside kind cluster name's control-plane node,
// or nil when that cluster does not exist.
func KindProber(name string) (Prober, error) {
	opt, err := kindcluster.DetectNodeProvider()
	if err != nil {
		return nil, err
	}
	p := kindcluster.NewProvider(opt)
	names, err := p.List()
	if err != nil {
		return nil, err
	}
	found := false
	for _, n := range names {
		found = found || n == name
	}
	if !found {
		return nil, nil
	}
	nodes, err := p.ListNodes(name)
	if err != nil {
		return nil, err
	}
	cps, err := nodeutils.ControlPlaneNodes(nodes)
	if err != nil || len(cps) == 0 {
		return nil, fmt.Errorf("kind cluster %s has no control-plane node: %v", name, err)
	}
	node := cps[0]
	return &kindVantage{cluster: name, run: func(ctx context.Context, args ...string) (string, int, error) {
		var stderr bytes.Buffer
		err := node.CommandContext(ctx, args[0], args[1:]...).SetStderr(&stderr).Run()
		return stderr.String(), exitCode(err), err
	}}, nil
}

func (k *kindVantage) OnThisHost() bool { return false }

func (k *kindVantage) Where() string { return "the bootstrap cluster's node (" + k.cluster + ")" }

// TCP connects with bash's /dev/tcp. The host and port are passed as
// arguments, never spliced into the script.
func (k *kindVantage) TCP(ctx context.Context, host string, port int, timeout time.Duration) (Outcome, error) {
	// Whole seconds, rounded up and at least one: timeout(1) treats 0 as no
	// limit at all.
	secs := strconv.Itoa(max(1, int((timeout+time.Second-1)/time.Second)))
	stderr, exit, err := k.run(ctx, "timeout", secs, "bash", "-c", `exec 3<>"/dev/tcp/$0/$1"`, host, strconv.Itoa(port))
	if err == nil {
		return Open, nil
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	switch s := strings.ToLower(stderr); {
	case strings.Contains(s, "connection refused"):
		return Refused, nil
	case strings.Contains(s, "no route to host"):
		return NoHost, nil
	case strings.Contains(s, "network is unreachable"):
		return NoRoute, nil
	case strings.TrimSpace(s) == "" && exit == timeoutExit:
		// timeout(1) ended the attempt: nothing answered.
		return NoAnswer, nil
	case strings.TrimSpace(s) == "":
		// Failed some other way (the exec itself, say): not an observation.
		return 0, fmt.Errorf("probe in the node failed: %w", err)
	default:
		return 0, fmt.Errorf("%s", strings.TrimSpace(stderr))
	}
}

// timeoutExit is timeout(1)'s exit status when it stopped the command.
const timeoutExit = 124

// exitCode digs the exit status out of a kind exec error (kind's RunError
// does not unwrap), or -1.
func exitCode(err error) int {
	var re *kindexec.RunError
	if errors.As(err, &re) {
		err = re.Inner
	}
	var ee *osexec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}
