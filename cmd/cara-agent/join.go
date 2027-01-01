package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/agent"
	"NYCU-SDC/caravanserai/internal/agent/identity"
	"NYCU-SDC/caravanserai/internal/atomicfile"

	"go.uber.org/zap"
	"golang.org/x/term"
)

const (
	defaultEnvFile  = "/etc/cara/agent.env"
	defaultDataRoot = "/var/lib/cara"
	// joinReadyTimeout bounds the wait for the started agent's first heartbeat.
	joinReadyTimeout = 2 * time.Minute
)

// joiner is what "cara-agent join" needs from the machine, replaced in tests.
type joiner struct {
	// startService enables and (re)starts the agent's service.
	startService func(ctx context.Context) error
	pollInterval time.Duration
	readyTimeout time.Duration
}

// runJoin enrols this machine as a Node: it trades a join token for the Node
// token and the settings cara-server has for the Node, writes both where the
// packaged service reads them, and starts the service.
func runJoin(ctx context.Context, args []string, stdin *os.File, out io.Writer) error {
	j := joiner{startService: startAgentService, pollInterval: 2 * time.Second, readyTimeout: joinReadyTimeout}

	fs := flag.NewFlagSet("cara-agent join", flag.ContinueOnError)
	server := fs.String("server", "", "cara-server address, for example http://10.0.0.1:8080 (required)")
	node := fs.String("node", "", "Node name the join token was issued for (required)")
	tokenFile := fs.String("token-file", "", "file holding the join token (default: ask, or read standard input)")
	envFile := fs.String("env-file", defaultEnvFile, "settings file the agent's service reads")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *server == "" || *node == "" || fs.NArg() > 0 {
		return errors.New("usage: cara-agent join --server <address> --node <name>")
	}
	u, err := url.Parse(*server)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("--server must be a URL such as http://10.0.0.1:8080, got %q", *server)
	}
	if err := v1.ValidateName(*node); err != nil {
		return fmt.Errorf("--node: %w", err)
	}
	token, err := readJoinToken(*tokenFile, stdin, out)
	if err != nil {
		return err
	}
	return j.join(ctx, strings.TrimRight(*server, "/"), *node, token, *envFile, out)
}

func (j joiner) join(ctx context.Context, server, node, joinToken, envFile string, out io.Writer) error {
	// Everything that can fail on this machine is tried before the join token
	// is used: it works only once.
	env, err := readEnvFile(envFile)
	if err != nil {
		return err
	}
	for key, want := range map[string]string{"SERVER_URL": server, "NODE_NAME": node} {
		if have := env.get(key); have != "" && strings.TrimRight(have, "/") != want {
			return fmt.Errorf("%s already sets %s=%s; remove that line to join as %s at %s", envFile, key, have, node, server)
		}
	}
	if env.get("AGENT_TOKEN_FILE") != "" {
		return fmt.Errorf("%s sets AGENT_TOKEN_FILE, which the agent would use instead of the token from this join; remove that line", envFile)
	}
	if err := checkWritable(filepath.Dir(envFile)); err != nil {
		return err
	}
	dataRoot := env.get("AGENT_DATA_ROOT")
	if dataRoot == "" {
		dataRoot = defaultDataRoot
	}
	identityDir := filepath.Join(dataRoot, "identity")
	if err := os.MkdirAll(identityDir, 0o700); err != nil {
		return fmt.Errorf("cannot create %s (run as root?): %w", identityDir, err)
	}
	if err := checkWritable(identityDir); err != nil {
		return err
	}

	client := agent.NewClient(zap.NewNop(), server, node)
	joined, err := client.JoinWithSettings(ctx, joinToken)
	if errors.Is(err, agent.ErrJoinRefused) {
		return fmt.Errorf("%w\nissue a new one with: caractl node token create %s", err, node)
	}
	if err != nil {
		return err
	}
	if err := identity.Keep(identityDir, joined.Token, joinToken); err != nil {
		return err
	}
	fmt.Fprintf(out, "Joined %s as Node %s.\n", server, node)

	env.set("SERVER_URL", server)
	env.set("NODE_NAME", node)
	if err := j.applySettings(env, joined, out); err != nil {
		return err
	}
	if err := env.write(); err != nil {
		return err
	}

	if err := j.startService(ctx); err != nil {
		return err
	}
	client.SetToken(joined.Token)
	return j.waitReady(ctx, client, env.get("HEADSCALE_URL") != "", out)
}

// applySettings puts the settings cara-server gave into env. A setting the
// operator already made there wins.
func (j joiner) applySettings(env *envFile, joined v1.NodeJoined, out io.Writer) error {
	dir := filepath.Dir(env.path)
	switch {
	case env.get("HEADSCALE_URL") != "":
		fmt.Fprintln(out, "Overlay: keeping the settings already there.")
	case joined.Overlay != nil:
		key := filepath.Join(dir, "headscale-preauth-key")
		if _, err := atomicfile.WriteFile(key, []byte(joined.Overlay.PreauthKey+"\n"), 0o600); err != nil {
			return err
		}
		env.set("HEADSCALE_URL", joined.Overlay.HeadscaleURL)
		env.set("HEADSCALE_PREAUTH_KEY_FILE", key)
		fmt.Fprintln(out, "Overlay: set up by cara-server.")
	default:
		fmt.Fprintln(out, "Overlay: cara-server has none configured.")
		// Without the overlay the server reaches the agent at this address.
		if env.get("AGENT_ADVERTISE_IP") == "" {
			ip, err := localAddressTowards(env.get("SERVER_URL"))
			if err != nil {
				return err
			}
			env.set("AGENT_ADVERTISE_IP", ip)
		}
	}

	switch s := joined.ObjectStore; {
	case env.get("S3_ENDPOINT") != "":
		fmt.Fprintln(out, "Backups: keeping the object store already there.")
	case s != nil:
		env.set("S3_ENDPOINT", s.Endpoint)
		env.set("S3_BUCKET", s.Bucket)
		if s.Region != "" {
			env.set("S3_REGION", s.Region)
		}
		env.set("S3_ACCESS_KEY", s.AccessKey)
		env.set("S3_SECRET_KEY", s.SecretKey)
		if s.CACert != "" {
			ca := filepath.Join(dir, "s3-ca.crt")
			if _, err := atomicfile.WriteFile(ca, []byte(s.CACert), 0o644); err != nil {
				return err
			}
			env.set("S3_CA_FILE", ca)
		}
		fmt.Fprintln(out, "Backups: set up by cara-server.")
	default:
		fmt.Fprintln(out, "Backups: cara-server has no object store configured; Managed volumes on this Node are not backed up.")
	}
	return nil
}

// waitReady waits until cara-server sees the Node, on the overlay when it uses
// one. A kept token from an earlier life does not make it pass: the heartbeat
// must be newer than this call.
func (j joiner) waitReady(ctx context.Context, client *agent.Client, overlay bool, out io.Writer) error {
	fmt.Fprintln(out, "Waiting for the agent...")
	before, _ := client.OwnNode(ctx)
	ctx, cancel := context.WithTimeout(ctx, j.readyTimeout)
	defer cancel()
	for {
		node, err := client.OwnNode(ctx)
		if err == nil && node.Status.State == v1.NodeStateReady && (!overlay || node.Status.Network.OverlayIP != "") &&
			(before == nil || node.Status.LastHeartbeat.After(before.Status.LastHeartbeat)) {
			fmt.Fprintf(out, "Node %s is Ready", node.Name)
			if overlay {
				fmt.Fprintf(out, " at %s on the overlay", node.Status.Network.OverlayIP)
			}
			fmt.Fprintln(out, ".")
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("this machine joined, but its agent is not Ready yet; see why with: journalctl -u cara-agent -n 50")
		case <-time.After(j.pollInterval):
		}
	}
}

func startAgentService(ctx context.Context) error {
	for _, args := range [][]string{{"enable", "cara-agent"}, {"restart", "cara-agent"}} {
		if out, err := exec.CommandContext(ctx, "systemctl", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// checkWritable reports whether files can be created in dir.
func checkWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".cara-join-*")
	if err != nil {
		return fmt.Errorf("cannot write to %s (run as root?): %w", dir, err)
	}
	_ = f.Close()
	return os.Remove(f.Name())
}

// readJoinToken reads the join token from path, or from stdin, hiding it when
// stdin is a terminal. It is not a flag, which would leave it in the shell
// history and the process list.
func readJoinToken(path string, stdin *os.File, out io.Writer) (string, error) {
	var raw []byte
	var err error
	switch {
	case path != "":
		raw, err = os.ReadFile(path)
	case term.IsTerminal(int(stdin.Fd())):
		fmt.Fprint(out, "Join token: ")
		raw, err = term.ReadPassword(int(stdin.Fd()))
		fmt.Fprintln(out)
	default:
		raw, err = io.ReadAll(io.LimitReader(stdin, 4096))
	}
	if err != nil {
		return "", fmt.Errorf("read the join token: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", errors.New("the join token is empty")
	}
	return token, nil
}

// localAddressTowards returns the address this machine reaches serverURL from.
func localAddressTowards(serverURL string) (string, error) {
	u, err := url.Parse(serverURL)
	if err != nil {
		return "", err
	}
	port := u.Port()
	if port == "" {
		port = "80"
	}
	// Connecting a UDP socket picks the route and sends nothing.
	conn, err := net.Dial("udp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return "", fmt.Errorf("find this machine's address towards %s: %w", serverURL, err)
	}
	defer func() { _ = conn.Close() }()
	return conn.LocalAddr().(*net.UDPAddr).IP.String(), nil
}

// envFile is a systemd EnvironmentFile, edited in place so its comments and the
// operator's own lines stay.
type envFile struct {
	path  string
	lines []string
}

// readEnvFile reads path; a missing file is an empty one.
func readEnvFile(path string) (*envFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read settings: %w", err)
	}
	f := &envFile{path: path}
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for sc.Scan() {
		f.lines = append(f.lines, sc.Text())
	}
	return f, sc.Err()
}

// get returns key's value, "" when unset. The last line wins, as in systemd.
func (f *envFile) get(key string) string {
	value := ""
	for _, line := range f.lines {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && strings.TrimSpace(k) == key {
			value = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return value
}

// set gives key this value, unless it has it already.
func (f *envFile) set(key, value string) {
	if f.get(key) != value {
		f.lines = append(f.lines, key+"="+value)
	}
}

func (f *envFile) write() error {
	_, err := atomicfile.WriteFile(f.path, []byte(strings.Join(f.lines, "\n")+"\n"), 0o600)
	return err
}
