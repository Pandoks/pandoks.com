package main

import (
	"context"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type userKey struct {
	path, public, normalized, fingerprint string
}

func newKeyFile(t *testing.T, args ...string) userKey {
	t.Helper()
	path := filepath.Join(t.TempDir(), "id")
	if output, err := exec.Command("ssh-keygen", append([]string{"-q", "-N", "", "-C", "me@laptop", "-f", path}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v %s", err, output)
	}
	public, err := os.ReadFile(path + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	listing, err := exec.Command("ssh-keygen", "-lf", path+".pub").Output()
	if err != nil {
		t.Fatal(err)
	}
	return userKey{
		path:        path,
		public:      string(public),
		normalized:  strings.Join(strings.Fields(string(public))[:2], " "),
		fingerprint: strings.Fields(string(listing))[1],
	}
}

func newUserKey(t *testing.T) userKey {
	t.Helper()
	return newKeyFile(t, "-t", "ed25519")
}

func TestParsePublicKey(t *testing.T) {
	for _, args := range [][]string{
		{"-t", "ed25519"},
		{"-t", "ecdsa", "-b", "256"},
		{"-t", "ecdsa", "-b", "384"},
		{"-t", "ecdsa", "-b", "521"},
		{"-t", "rsa", "-b", "2048"},
	} {
		generated := newKeyFile(t, args...)
		key, err := parsePublicKey(generated.public)
		if err != nil || key.Fingerprint != generated.fingerprint || key.line != generated.normalized {
			t.Errorf("%v: got %+v, %v; want %s", args, key, err, generated.fingerprint)
		}
	}

	valid := newUserKey(t)
	private, err := os.ReadFile(valid.path)
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"empty":            "",
		"private key":      string(private),
		"options":          `command="/bin/sh" ` + valid.normalized,
		"certificate":      strings.Replace(valid.normalized, "ssh-ed25519", "ssh-ed25519-cert-v01@openssh.com", 1),
		"second line":      valid.normalized + "\n" + valid.normalized,
		"carriage return":  valid.normalized + "\r" + valid.normalized,
		"wrong type":       strings.Replace(valid.normalized, "ssh-ed25519", "ssh-rsa", 1),
		"truncated":        valid.normalized[:len(valid.normalized)-8],
		"trailing data":    valid.normalized + "AAAA",
		"huge length":      "ssh-ed25519 /////w==",
		"weak RSA":         newKeyFile(t, "-t", "rsa", "-b", "1024").public,
		"point off curve":  "ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAAADBAEB",
		"unsupported type": "ssh-dss AAAAB3NzaC1kc3M=",
	} {
		if key, err := parsePublicKey(text); err == nil {
			t.Errorf("%s: accepted %+v", name, key)
		}
	}
}

func freePort(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	return port
}

func startSSHD(t *testing.T, port string, cmd *exec.Cmd) (stop func()) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "sshd.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Each connection runs in its own process group, which ends with the daemon in a container but not here.
	stop = func() {
		connections, _ := exec.Command("pgrep", "-P", strconv.Itoa(cmd.Process.Pid)).Output()
		for _, group := range strings.Fields(string(connections)) {
			_ = exec.Command("kill", "-KILL", "--", "-"+group).Run()
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			stop()
		}
		_ = logFile.Close()
		if t.Failed() {
			output, _ := os.ReadFile(logPath)
			t.Logf("sshd on port %s:\n%s", port, output)
		}
	})
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if conn, err := net.Dial("tcp4", "127.0.0.1:"+port); err == nil {
			_ = conn.Close()
			return stop
		}
		if time.Now().After(deadline) {
			t.Fatalf("sshd did not listen on port %s", port)
		}
	}
}

func writeFile(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// mountedFiles resolves the pod's projected config volume the way the kubelet does.
func mountedFiles(t *testing.T, fake *fakeKube, id string) map[string]string {
	t.Helper()
	data, err := json.Marshal(fake.objects[sandboxesPath+"/"+id])
	if err != nil {
		t.Fatal(err)
	}
	var stored sandbox
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	pod := stored.Spec.PodTemplate
	mounted := slices.IndexFunc(pod.Spec.Volumes, func(vol volume) bool { return vol.Name == configVolume })
	files := map[string]string{}
	for _, source := range pod.Spec.Volumes[mounted].Projected["sources"].([]any) {
		if secret, ok := source.(map[string]any)["secret"].(map[string]any); ok {
			if secret["name"] == "sandbox-gateway-ca" {
				continue // sshd does not read it
			}
			for name, content := range fake.objects[secretsPath+"/"+secret["name"].(string)]["stringData"].(map[string]any) {
				files[name] = content.(string)
			}
			continue
		}
		if token, ok := source.(map[string]any)["serviceAccountToken"].(map[string]any); ok {
			files[token["path"].(string)] = "token for " + token["audience"].(string)
			continue
		}
		for _, item := range source.(map[string]any)["downwardAPI"].(map[string]any)["items"].([]any) {
			field := item.(map[string]any)["fieldRef"].(map[string]any)["fieldPath"].(string)
			annotation := strings.TrimSuffix(strings.TrimPrefix(field, "metadata.annotations['"), "']")
			files[item.(map[string]any)["path"].(string)] = pod.Metadata.Annotations[annotation]
		}
	}
	return files
}

// startWorkspace runs the pod's start script with its mounted files; refresh rewrites them like the kubelet.
func startWorkspace(t *testing.T, fake *fakeKube, id string) (port string, refresh func()) {
	t.Helper()
	dir := t.TempDir()
	port = freePort(t)
	refresh = func() {
		for name, content := range mountedFiles(t, fake, id) {
			text := strings.NewReplacer(configDir, dir, "Port 2222", "Port "+port+"\nListenAddress 127.0.0.1").Replace(content)
			writeFile(t, filepath.Join(dir, name), text)
		}
	}
	refresh()
	passwd := writeFile(t, filepath.Join(dir, "passwd"), "sandbox:x:1000:1000::/home/sandbox:/bin/sh\n")
	script := strings.NewReplacer(configDir, dir, "/etc/passwd", passwd).Replace(workspaceStart)
	cmd := exec.Command("/bin/sh", "-euc", script)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=/home/sandbox", "HTTPS_PROXY=http://10.43.0.50:3129", "NO_PROXY=localhost,127.0.0.1,::1", "NOTES=first line\nINJECTED=yes"}
	startSSHD(t, port, cmd)
	return port, refresh
}

func TestSSHThroughRelay(t *testing.T) {
	srv, fake := newTestServer(t)
	handler := srv.publicHandler()
	aliceKey, videoKey, bobKey, strangerKey := newUserKey(t), newUserKey(t), newUserKey(t), newUserKey(t)
	srv.relayHost, srv.relayPort = "127.0.0.1", freePort(t)
	relayPrivate, relayPublic, err := generateHostKey()
	if err != nil {
		t.Fatal(err)
	}
	srv.relayKey = relayPublic

	aliceView := mustCreate(t, handler, alice, "app", aliceKey.public)
	videoView := mustCreate(t, handler, alice, "video", videoKey.public)
	bobView := mustCreate(t, handler, bob, "app", bobKey.public)
	alicePort, _ := startWorkspace(t, fake, aliceView["id"].(string))
	videoPort, refreshVideo := startWorkspace(t, fake, videoView["id"].(string))
	bobPort, _ := startWorkspace(t, fake, bobView["id"].(string))
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	// Cluster names do not resolve here, so every generated text points at the local daemons instead.
	replacements := []string{"User jump", "User " + account.Username, "User sandbox", "User " + account.Username}
	for port, view := range map[string]map[string]any{alicePort: aliceView, videoPort: videoView, bobPort: bobView} {
		address := view["id"].(string) + ".sandbox.svc.cluster.local"
		replacements = append(replacements,
			address+":2222", "127.0.0.1:"+port,
			"["+address+"]:2222", "[127.0.0.1]:"+port,
			address+"\n  Port 2222", "127.0.0.1\n  Port "+port,
		)
	}
	local := strings.NewReplacer(replacements...)

	var current atomic.Pointer[server]
	current.Store(srv)
	lookup := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder := httptest.NewRecorder()
		current.Load().relayHandler().ServeHTTP(recorder, r)
		w.WriteHeader(recorder.Code)
		_, _ = local.WriteString(w, recorder.Body.String())
	}))
	defer lookup.Close()

	dir := t.TempDir()
	relayConfig, err := os.ReadFile("relay_sshd_config")
	if err != nil {
		t.Fatal(err)
	}
	usersPath := writeFile(t, filepath.Join(dir, "users.txt"), srv.usersFile)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: lookup.Certificate().Raw})
	relayConfigPath := writeFile(t, filepath.Join(dir, "relay_config"), strings.NewReplacer(
		"Port 2222", "Port "+srv.relayPort+"\nListenAddress 127.0.0.1",
		"/etc/workspace-relay/host_key", writeFile(t, filepath.Join(dir, "relay_key"), relayPrivate),
		"https://workspace-access.sandbox-system.svc.cluster.local:8081", lookup.URL,
		"/etc/workspace-access/ca.crt", writeFile(t, filepath.Join(dir, "ca.crt"), string(ca)),
		"/etc/workspace-users/users.txt", usersPath,
		"AuthorizedKeysCommandUser jump", "AuthorizedKeysCommandUser "+account.Username,
	).Replace(string(relayConfig)))
	// The relay image has a newer OpenSSH, but Ubuntu 24.04 runs these tests with 9.6, which rejects this option.
	if output, _ := exec.Command("/usr/sbin/sshd", "-t", "-f", relayConfigPath).CombinedOutput(); strings.Contains(string(output), "Bad configuration option: PerSourcePenalties") {
		config, err := os.ReadFile(relayConfigPath)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, relayConfigPath, strings.Replace(string(config), "PerSourcePenalties no\n", "", 1))
	}
	startRelay := func() (stop func()) {
		return startSSHD(t, srv.relayPort, exec.Command("/usr/sbin/sshd", "-D", "-e", "-f", relayConfigPath))
	}
	stopRelay := startRelay()

	for hop, port := range map[string]string{"relay": srv.relayPort, "workspace": alicePort} {
		pending := make([]net.Conn, 24)
		for i := range pending {
			if pending[i], err = net.Dial("tcp4", "127.0.0.1:"+port); err != nil {
				t.Fatal(err)
			}
		}
		for i, conn := range pending {
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			greeting := make([]byte, len("SSH-2.0-"))
			if _, err := io.ReadFull(conn, greeting); err != nil || string(greeting) != "SSH-2.0-" {
				t.Errorf("%s with 24 pending logins, connection %d = %q, %v", hop, i, greeting, err)
			}
		}
		for _, conn := range pending {
			_ = conn.Close()
		}
	}

	// The views were made before the relay key and port were known.
	configFor := func(name, user, id string, keys ...userKey) string {
		_, view := call(t, handler, user, "GET", "/api/workspaces/"+id, nil)
		access := view["ssh"].(map[string]any)
		knownHosts := writeFile(t, filepath.Join(dir, name+"_known_hosts"), local.Replace(access["knownHosts"].(string)))
		identities := ""
		for _, key := range keys {
			identities += "  IdentityFile " + key.path + "\n"
		}
		return writeFile(t, filepath.Join(dir, name+"_config"), local.Replace(access["config"].(string))+fmt.Sprintf(`
Host *
%s  IdentitiesOnly yes
  IdentityAgent none
  UserKnownHostsFile %s
  GlobalKnownHostsFile /dev/null
  BatchMode yes
  ConnectTimeout 10
`, identities, knownHosts))
	}
	aliceConfig := configFor("alice", alice, aliceView["id"].(string), aliceKey)
	bobConfig := configFor("bob", bob, bobView["id"].(string), bobKey)
	strangerConfig := configFor("stranger", alice, aliceView["id"].(string), strangerKey)

	run := func(config, stdin string, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "ssh", append([]string{"-F", config}, args...)...)
		cmd.Stdin = strings.NewReader(stdin)
		output, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			return string(output), ctx.Err()
		}
		return string(output), err
	}
	const relay, target = "pandoks-workspace-relay", "workspace-app"

	for name, config := range map[string]string{"alice": aliceConfig, "bob": bobConfig} {
		output, err := run(config, "", target, `printf '%s|%s|%s|%s' "$HOME" "$HTTPS_PROXY" "$NO_PROXY" "${INJECTED-unset}"`)
		if err != nil || output != "/home/sandbox|http://10.43.0.50:3129|localhost,127.0.0.1,::1|unset" {
			t.Errorf("%s session = %q, %v", name, output, err)
		}
	}
	if output, err := run(aliceConfig, "", "-tt", target, "tty"); err != nil || !strings.HasPrefix(output, "/dev/") {
		t.Errorf("PTY = %q, %v", output, err)
	}
	sftp := exec.CommandContext(t.Context(), "sftp", "-F", aliceConfig, "-b", "-", target)
	sftp.Stdin = strings.NewReader("ls " + dir)
	if output, err := sftp.CombinedOutput(); err != nil || !strings.Contains(string(output), "relay_config") {
		t.Errorf("SFTP listing = %q, %v", output, err)
	}

	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, "served") }))
	defer page.Close()
	pageAddress := strings.TrimPrefix(page.URL, "http://")
	const get = "GET / HTTP/1.0\r\n\r\n"
	if output, err := run(aliceConfig, get, "-W", pageAddress, target); err != nil || !strings.HasSuffix(output, "served") {
		t.Errorf("localhost forward inside the workspace = %q, %v", output, err)
	}

	// macOS limits socket paths to 104 bytes, which t.TempDir can exceed.
	socketDir, err := os.MkdirTemp("/tmp", "ws")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(socketDir) }()
	socketPath := filepath.Join(socketDir, "agent.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		_ = http.Serve(listener, page.Config.Handler)
	}()
	fetchSocket := func(host string) (string, error) {
		port := freePort(t)
		forward := exec.CommandContext(t.Context(), "ssh", "-F", aliceConfig, "-N", "-L", "127.0.0.1:"+port+":"+socketPath, host)
		if err := forward.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = forward.Process.Kill(); _ = forward.Wait() }()
		output, err := exec.CommandContext(t.Context(), "curl", "-sS", "--retry", "20", "--retry-connrefused", "--retry-delay", "1", "http://127.0.0.1:"+port).Output()
		return string(output), err
	}
	if output, err := fetchSocket(target); err != nil || output != "served" {
		t.Errorf("Unix socket forward inside the workspace = %q, %v", output, err)
	}
	if output, err := fetchSocket(relay); err == nil {
		t.Errorf("Unix socket forward on the relay = %q", output)
	}

	for _, tc := range []struct {
		name, config, want string
		args               []string
	}{
		{"unknown key", strangerConfig, "Permission denied (publickey)", []string{target, "true"}},
		{"bob to alice's workspace", bobConfig, "administratively prohibited", []string{"-W", "127.0.0.1:" + alicePort, relay}},
		{"relay to another port", aliceConfig, "administratively prohibited", []string{"-W", pageAddress, relay}},
		{"relay to another host", aliceConfig, "administratively prohibited", []string{"-W", "192.0.2.1:2222", relay}},
		{"relay shell", aliceConfig, "open failed", []string{relay, "true"}},
		{"relay SFTP", aliceConfig, "open failed", []string{"-s", relay, "sftp"}},
		{"relay remote forward", aliceConfig, "remote port forwarding failed", []string{"-N", "-o", "ExitOnForwardFailure=yes", "-R", "0:127.0.0.1:1", relay}},
	} {
		if output, err := run(tc.config, get, tc.args...); err == nil || context.DeadlineExceeded == err || !strings.Contains(output, tc.want) {
			t.Errorf("%s = %q, %v; want a refusal containing %q", tc.name, output, err, tc.want)
		}
	}

	videoID := videoView["id"].(string)
	for name, keys := range map[string][]userKey{"app key first": {aliceKey, videoKey}, "video key first": {videoKey, aliceKey}} {
		if output, err := run(configFor("video", alice, videoID, keys...), "", "workspace-video", "echo reached"); err != nil || output != "reached\n" {
			t.Errorf("two loaded keys, %s = %q, %v", name, output, err)
		}
	}
	if output, err := run(configFor("video", alice, videoID, aliceKey), "", "workspace-video", "true"); err == nil || !strings.Contains(output, "Permission denied (publickey)") {
		t.Errorf("another workspace's key = %q, %v", output, err)
	}

	newKey := newUserKey(t)
	if status, body := call(t, handler, alice, "PUT", "/api/workspaces/"+videoID+"/keys", map[string]any{"publicKeys": []string{newKey.public}}); status != http.StatusOK {
		t.Fatalf("replace keys = %d %v", status, body)
	}
	refreshVideo()
	if output, err := run(configFor("video", alice, videoID, newKey), "", "workspace-video", "echo reached"); err != nil || output != "reached\n" {
		t.Errorf("new key = %q, %v", output, err)
	}
	if output, err := run(configFor("video", alice, videoID, aliceKey, videoKey), "", "workspace-video", "true"); err == nil || !strings.Contains(output, "Permission denied (publickey)") {
		t.Errorf("replaced key = %q, %v", output, err)
	}

	if status, body := call(t, handler, alice, "DELETE", "/api/workspaces/"+aliceView["id"].(string), nil); status != http.StatusNoContent {
		t.Fatalf("delete = %d %v", status, body)
	}
	if output, err := run(aliceConfig, "", target, "true"); err == nil || !strings.Contains(output, "Permission denied (publickey)") {
		t.Errorf("released workspace = %q, %v", output, err)
	}

	videoConfig := configFor("video", alice, videoID, newKey)
	controlPath := filepath.Join(socketDir, "mux")
	master := exec.CommandContext(t.Context(), "ssh", "-F", videoConfig, "-M", "-S", controlPath, "-N", relay)
	if err := master.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = master.Process.Kill(); _ = master.Wait() }()
	forwardThroughMaster := func() (string, error) {
		return run(videoConfig, "", "-S", controlPath, "-o", "ProxyCommand=false", "-W", "127.0.0.1:"+videoPort, relay)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		output, err := forwardThroughMaster()
		if err == nil && strings.HasPrefix(output, "SSH-2.0-") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("multiplexed forward of an invited user = %q, %v", output, err)
		}
	}

	bobOnly := &server{kube: srv.kube, users: []string{bob}, usersFile: bob + "\n"}
	current.Store(bobOnly)
	if output, err := run(bobConfig, "", target, "true"); err == nil || !strings.Contains(output, "Permission denied (publickey)") {
		t.Errorf("relay with an outdated user list = %q, %v", output, err)
	}
	stopRelay()
	writeFile(t, usersPath, bobOnly.usersFile)
	startRelay()
	if output, err := forwardThroughMaster(); err == nil {
		t.Errorf("multiplexed forward of a removed user = %q", output)
	}
	if output, err := run(videoConfig, "", "workspace-video", "true"); err == nil || !strings.Contains(output, "Permission denied (publickey)") {
		t.Errorf("removed user = %q, %v", output, err)
	}
	if output, err := run(bobConfig, "", target, "echo reached"); err != nil || output != "reached\n" {
		t.Errorf("remaining user = %q, %v", output, err)
	}
}
