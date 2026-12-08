package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"filipecosta90/redis-zbench-go/internal/tlsbench"
	"github.com/mediocregopher/radix/v3"
)

const testPassword = "disposable-zbench-test"
const testSuite = "TLS_AES_128_GCM_SHA256"

type certificates struct{ ca, server, serverKey, client, clientKey string }

func testCertificates(t *testing.T, dnsOnly bool) certificates {
	t.Helper()
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), Subject: pkix.Name{CommonName: "zbench ephemeral CA"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, kind string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: data}), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	result := certificates{ca: write("ca.pem", "CERTIFICATE", der)}
	ca, err = x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"server", "client"} {
		leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		leaf := &x509.Certificate{SerialNumber: big.NewInt(int64(i + 2)), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
		if name == "server" {
			leaf.DNSNames = []string{"localhost"}
			if !dnsOnly {
				leaf.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
			}
			leaf.ExtKeyUsage = append(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth)
		}
		der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &leafKey.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
		if err != nil {
			t.Fatal(err)
		}
		certPath := write(name+".pem", "CERTIFICATE", der)
		keyPath := write(name+".key", "PRIVATE KEY", keyDER)
		if name == "server" {
			result.server, result.serverKey = certPath, keyPath
		} else {
			result.client, result.clientKey = certPath, keyPath
		}
	}
	return result
}

func redisExecutable(t *testing.T) string {
	t.Helper()
	if path := os.Getenv("REDIS_SERVER"); path != "" {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
		return path
	}
	path, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("integration tests require REDIS_SERVER or redis-server on PATH (TLS groups and OpenSSL 3.5+)")
	}
	return path
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	return port
}

type redisProcess struct {
	port, tlsPort, busPort int
	admin                  radix.Conn
}

func startRedis(t *testing.T, certs certificates, group string, cluster bool) redisProcess {
	t.Helper()
	bin := redisExecutable(t)
	dir := t.TempDir()
	p := redisProcess{port: freePort(t), tlsPort: freePort(t), busPort: freePort(t)}
	config := fmt.Sprintf("bind 127.0.0.1\nprotected-mode no\nport %d\nsave \"\"\nappendonly no\ndir %s\nrequirepass %s\n", p.port, dir, testPassword)
	if group != "" {
		config += fmt.Sprintf("tls-port %d\ntls-cert-file %s\ntls-key-file %s\ntls-ca-cert-file %s\ntls-auth-clients yes\ntls-protocols TLSv1.3\ntls-ciphersuites %s\ntls-groups %s\n", p.tlsPort, certs.server, certs.serverKey, certs.ca, testSuite, group)
	}
	if cluster {
		config += fmt.Sprintf("cluster-enabled yes\ncluster-config-file nodes.conf\ncluster-node-timeout 1000\ncluster-port %d\ncluster-announce-ip 127.0.0.1\ncluster-announce-port %d\ncluster-announce-tls-port %d\ncluster-announce-bus-port %d\ntls-cluster yes\nmasterauth %s\n", p.busPort, p.port, p.tlsPort, p.busPort, testPassword)
	}
	configPath := filepath.Join(dir, "redis.conf")
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "redis.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, configPath)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	t.Cleanup(func() { cmd.Process.Kill(); <-exited; logFile.Close() })
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			logs, _ := os.ReadFile(logPath)
			t.Fatalf("Redis exited; requires a TLS groups capable build:\n%s", logs)
		default:
		}
		conn, err := radix.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.port), radix.DialAuthPass(testPassword), radix.DialTimeout(200*time.Millisecond))
		if err == nil {
			p.admin = conn
			t.Cleanup(func() { conn.Close() })
			if group != "" {
				var settings map[string]string
				if err := conn.Do(radix.Cmd(&settings, "CONFIG", "GET", "tls-groups", "tls-protocols", "tls-ciphersuites")); err != nil {
					t.Fatal(err)
				}
				if settings["tls-groups"] != group || settings["tls-protocols"] != "TLSv1.3" || settings["tls-ciphersuites"] != testSuite {
					t.Fatalf("unexpected endpoint settings: %v", settings)
				}
				t.Logf("verified Redis endpoint %d: %v", p.tlsPort, settings)
			}
			return p
		}
		time.Sleep(20 * time.Millisecond)
	}
	logs, _ := os.ReadFile(logPath)
	t.Fatalf("Redis did not start: %s", logs)
	return p
}

func tlsArgs(c certificates, p redisProcess, group string) []string {
	return []string{"--tls", "--cacert", c.ca, "--cert", c.client, "--key", c.clientKey, "--tls-groups", group, "--tls-version", "TLSv1.3", "--tls-ciphersuites", testSuite, "--tls-percentiles", "50,99,99.9,100", "-a", testPassword, "-p", strconv.Itoa(p.tlsPort)}
}

func runTestBenchmark(t *testing.T, args []string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out bytes.Buffer
	if err := run(ctx, args, &out); err != nil {
		t.Fatalf("benchmark failed: %v\n%s", err, out.String())
	}
	return out.String()
}

func requireOutput(t *testing.T, output string, fragments ...string) {
	t.Helper()
	for _, fragment := range fragments {
		if !strings.Contains(output, fragment) {
			t.Fatalf("missing %q in:\n%s", fragment, output)
		}
	}
}

func TestRedisStandaloneWorkloads(t *testing.T) {
	redisExecutable(t)
	certs := testCertificates(t, false)
	for _, group := range []string{"X25519", "X25519MLKEM768"} {
		t.Run(group, func(t *testing.T) {
			p := startRedis(t, certs, group, false)
			base := tlsArgs(certs, p, group)
			out := runTestBenchmark(t, append(base, "-mode", "load", "-r", "31", "-r-start", "100", "-c", "3", "-pipeline", "4", "-key-elements-min", "5", "-key-elements-max", "5", "-d", "16"))
			requireOutput(t, out, "Total Issued commands 31\n", "Total Completed commands 31\n", "Total Errors 0", "group "+group, testSuite, "certificate ECDSA", "p99 N/A", "p99.9 N/A", "TLS handshake (us) [s=", "peer=true", "session cache enabled=false")
			var size int
			if err := p.admin.Do(radix.Cmd(&size, "DBSIZE")); err != nil || size != 31 {
				t.Fatalf("DBSIZE=%d err=%v", size, err)
			}
			for i := uint64(100); i < 131; i++ {
				var values []string
				if err := p.admin.Do(radix.Cmd(&values, "ZRANGE", getBenchKeyName(i), "0", "-1", "WITHSCORES")); err != nil {
					t.Fatal(err)
				}
				if len(values) != 10 {
					t.Fatalf("key %d: %v", i, values)
				}
				prev := -1.0
				for j := 1; j < len(values); j += 2 {
					score, err := strconv.ParseFloat(values[j], 64)
					if err != nil || score < prev || score < 0 || score > 1 {
						t.Fatalf("bad score ordering: %v", values)
					}
					prev = score
				}
			}
			for _, query := range []string{"zrange-byscore", "zrange-byscore-rev", "zrevrangebylex"} {
				if query == "zrevrangebylex" {
					for i := uint64(100); i < 131; i++ {
						key := getBenchKeyName(i)
						if err := p.admin.Do(radix.Pipeline(radix.Cmd(nil, "DEL", key), radix.Cmd(nil, "ZADD", key, "0", "a"))); err != nil {
							t.Fatal(err)
						}
					}
				}
				for _, multi := range []bool{false, true} {
					args := append(append([]string{}, base...), "-mode", "query", "-query", query, "-r", "31", "-r-start", "100", "-n", "23", "-c", "3", "-pipeline", "4", "-print-histogram")
					if multi {
						args = append(args, "-multi")
					}
					out = runTestBenchmark(t, args)
					requireOutput(t, out, "Total Issued commands 23\n", "Total Completed commands 23\n", "Total processed replies 23\n", "Total Errors 0")
					if query != "zrevrangebylex" {
						requireOutput(t, out, "Size: 5\tCount: 23")
					} else {
						requireOutput(t, out, "Size: 1\tCount: 23")
					}
				}
			}
		})
	}
}

func TestRedisPlaintextAndOrdinaryTLS(t *testing.T) {
	redisExecutable(t)
	p := startRedis(t, certificates{}, "", false)
	out := runTestBenchmark(t, []string{"-mode", "load", "-p", strconv.Itoa(p.port), "-a", testPassword, "-c", "2", "-r", "7", "-pipeline", "3"})
	requireOutput(t, out, "Total Issued commands 7\n", "Total Errors 0")
	if strings.Contains(out, "TLS") {
		t.Fatalf("plaintext emitted TLS stats: %s", out)
	}
	certs := testCertificates(t, false)
	p = startRedis(t, certs, "X25519", false)
	args := []string{"--tls", "--cacert", certs.ca, "--cert", certs.client, "--key", certs.clientKey, "-p", strconv.Itoa(p.tlsPort), "-a", testPassword}
	out = runTestBenchmark(t, append(args, "-mode", "query", "-r", "1", "-c", "1", "-n", "1"))
	requireOutput(t, out, "requested groups: \"\"", "TLS handshakes: 1 full", "Total Completed commands 1")
	if err := p.admin.Do(radix.Cmd(nil, "CONFIG", "SET", "tls-auth-clients", "no")); err != nil {
		t.Fatal(err)
	}
	args = append(args, "--cert", "", "--key", "", "-mode", "query", "-r", "1", "-c", "1", "-n", "1")
	out = runTestBenchmark(t, args)
	requireOutput(t, out, "TLS handshakes: 1 full", "Total Completed commands 1")
	if err := p.admin.Do(radix.Cmd(nil, "CONFIG", "SET", "tls-protocols", "TLSv1.2")); err != nil {
		t.Fatal(err)
	}
	out = runTestBenchmark(t, args)
	requireOutput(t, out, "First TLS connection: TLS 1.2", "Total Completed commands 1")
	var failed bytes.Buffer
	if err := run(context.Background(), append(args, "--tls-version", "TLSv1.3"), &failed); err == nil {
		t.Fatal("exact TLS 1.3 accepted a TLS 1.2 server")
	}
	requireOutput(t, failed.String(), "0 full, 0 resumed, 1 failed")
}

func TestTLSOptionValidation(t *testing.T) {
	for _, extra := range [][]string{
		{"--tls-groups", "X25519"}, {"--cacert", "missing"}, {"--tls", "--tls-groups", "bad"},
		{"--tls", "--tls-groups", "X25519MLKEM768:X25519MLKEM768"}, {"--tls", "--tls-version", "TLSv1.4"},
		{"--tls", "--tls-groups", "X25519", "--tls-version", "TLSv1.2"}, {"--tls", "--tls-ciphersuites", "bad"},
		{"--tls", "--tls-percentiles", "NaN"}, {"--tls", "--tls-percentiles", "101"}, {"--tls", "--cert", "missing"},
	} {
		var out bytes.Buffer
		args := append([]string{"-mode", "load", "-r", "1", "-c", "1"}, extra...)
		if err := run(context.Background(), args, &out); err == nil || !strings.Contains(err.Error(), "TLS configuration") {
			t.Fatalf("args=%v err=%v output=%s", extra, err, &out)
		}
	}
}

func TestRedisTLSFailureReports(t *testing.T) {
	redisExecutable(t)
	certs := testCertificates(t, true)
	p := startRedis(t, certs, "X25519", false)
	wrongCA := testCertificates(t, false)
	for _, tc := range []struct {
		name  string
		extra []string
		want  string
	}{
		{"hostname", nil, "1 failed"},
		{"CA", []string{"-h", "localhost", "--cacert", wrongCA.ca}, "1 failed"},
		{"client-certificate", []string{"-h", "localhost", "--cert", "", "--key", ""}, "TLS handshakes:"},
		{"untrusted-client-certificate", []string{"-h", "localhost", "--cert", wrongCA.client, "--key", wrongCA.clientKey}, "TLS handshakes:"},
		{"incompatible-group", []string{"-h", "localhost", "--tls-groups", "X25519MLKEM768"}, "1 failed"},
		{"suite", []string{"-h", "localhost", "--tls-ciphersuites", "TLS_AES_256_GCM_SHA384"}, "suite mismatches: 1"},
		{"tcp", []string{"-h", "localhost", "-p", strconv.Itoa(freePort(t))}, "TCP failures: 1"},
		{"auth", []string{"-h", "localhost", "-a", "wrong-password"}, "TLS handshakes: 1 full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append(tlsArgs(certs, p, "X25519"), "-mode", "query", "-c", "1", "-n", "1", "-r", "1")
			args = append(args, tc.extra...)
			var out bytes.Buffer
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := run(ctx, args, &out); err == nil {
				t.Fatalf("expected failure: %s", &out)
			}
			requireOutput(t, out.String(), tc.want, "TLS handshake latency (us):")
		})
	}
	if err := p.admin.Do(radix.Cmd(nil, "SET", getBenchKeyName(0), "not-a-zset")); err != nil {
		t.Fatal(err)
	}
	args := append(tlsArgs(certs, p, "X25519"), "-h", "localhost", "-mode", "query", "-c", "1", "-r", "1", "-n", "1")
	for _, multi := range []bool{false, true} {
		var out bytes.Buffer
		command := append([]string{}, args...)
		if multi {
			command = append(command, "-multi")
		}
		if err := run(context.Background(), command, &out); err == nil || !strings.Contains(err.Error(), "WRONGTYPE") {
			t.Fatalf("err=%v output=%s", err, &out)
		}
		requireOutput(t, out.String(), "Total Errors 1", "Total Completed commands 0", "TLS handshakes: 1 full", "0 failed")
	}
}

func measuredDial(t *testing.T, certs certificates, group string) (radix.ConnFunc, *tlsbench.Recorder) {
	t.Helper()
	cfg, rec, err := (tlsOptions{enabled: true, ca: certs.ca, cert: certs.client, key: certs.clientKey, measurement: tlsbench.Options{Groups: group, Version: "TLSv1.3", ExpectedSuite: testSuite}}).configure()
	if err != nil {
		t.Fatal(err)
	}
	return newConnFunc(context.Background(), testPassword, cfg, rec, &net.Dialer{Timeout: 2 * time.Second}), rec
}

func forceReconnect(t *testing.T, pool radix.Client, admin radix.Conn, rec *tlsbench.Recorder) {
	t.Helper()
	var id int64
	if err := pool.Do(radix.Cmd(&id, "CLIENT", "ID")); err != nil {
		t.Fatal(err)
	}
	before := rec.Snapshot().Observations
	if err := admin.Do(radix.Cmd(nil, "CLIENT", "KILL", "ID", strconv.FormatInt(id, 10))); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		err := pool.Do(radix.Cmd(nil, "PING"))
		if err == nil && rec.Snapshot().Observations > before {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("pool did not reconnect: before=%d after=%+v", before, rec.Snapshot())
}

func TestRedisStandaloneReconnect(t *testing.T) {
	redisExecutable(t)
	certs := testCertificates(t, false)
	for _, group := range []string{"X25519", "X25519MLKEM768"} {
		t.Run(group, func(t *testing.T) {
			p := startRedis(t, certs, group, false)
			dial, rec := measuredDial(t, certs, group)
			pool, err := getStandaloneConn(fmt.Sprintf("127.0.0.1:%d", p.tlsPort), dial, 1)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			forceReconnect(t, pool, p.admin, rec)
			if s := rec.Snapshot(); s.Full < 2 || s.Resumed != 0 || s.Failed != 0 || s.First.Group != group {
				t.Fatalf("%+v", s)
			}
		})
	}
}

func startCluster(t *testing.T, certs certificates, group string) []redisProcess {
	t.Helper()
	nodes := make([]redisProcess, 3)
	for i := range nodes {
		nodes[i] = startRedis(t, certs, group, true)
	}
	for i, node := range nodes {
		if i > 0 {
			if err := nodes[0].admin.Do(radix.Cmd(nil, "CLUSTER", "MEET", "127.0.0.1", strconv.Itoa(node.tlsPort), strconv.Itoa(node.busPort))); err != nil {
				t.Fatal(err)
			}
		}
		start, end := i*16384/len(nodes), (i+1)*16384/len(nodes)
		args := make([]string, 0, end-start+1)
		args = append(args, "ADDSLOTS")
		for slot := start; slot < end; slot++ {
			args = append(args, strconv.Itoa(slot))
		}
		if err := node.admin.Do(radix.Cmd(nil, "CLUSTER", args...)); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		ready := true
		for _, node := range nodes {
			var info string
			if err := node.admin.Do(radix.Cmd(&info, "CLUSTER", "INFO")); err != nil {
				t.Fatal(err)
			}
			ready = ready && strings.Contains(info, "cluster_state:ok") && strings.Contains(info, "cluster_known_nodes:3")
		}
		if ready {
			return nodes
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("cluster did not become ready")
	return nil
}

func TestRedisClusterWorkloadsAndReconnect(t *testing.T) {
	redisExecutable(t)
	certs := testCertificates(t, false)
	for _, group := range []string{"X25519", "X25519MLKEM768"} {
		t.Run(group, func(t *testing.T) {
			nodes := startCluster(t, certs, group)
			base := append(tlsArgs(certs, nodes[0], group), "--oss-cluster", "-c", "3", "-r", "32771", "-pipeline", "4")
			out := runTestBenchmark(t, append(append([]string{}, base...), "-mode", "load", "-key-elements-min", "2", "-key-elements-max", "2", "-d", "16"))
			requireOutput(t, out, "Total Issued commands 32771\n", "Total Completed commands 32771\n", "Total Errors 0", "group "+group)
			var total int
			for _, node := range nodes {
				var count int
				if err := node.admin.Do(radix.Cmd(&count, "DBSIZE")); err != nil {
					t.Fatal(err)
				}
				if count == 0 {
					t.Fatal("load did not reach every cluster node")
				}
				total += count
				requireOutput(t, out, fmt.Sprintf("Redis server 127.0.0.1:%d:", node.tlsPort))
			}
			if total != 32771 {
				t.Fatalf("total cluster keys=%d", total)
			}
			for _, query := range []string{"zrange-byscore", "zrange-byscore-rev", "zrevrangebylex"} {
				for _, multi := range []bool{false, true} {
					args := append(append([]string{}, base...), "-mode", "query", "-query", query, "-n", "101", "-print-histogram")
					if multi {
						args = append(args, "-multi")
					}
					out := runTestBenchmark(t, args)
					requireOutput(t, out, "Total Issued commands 101\n", "Total Completed commands 101\n", "Total processed replies 101\n", "Total Errors 0")
					if query != "zrevrangebylex" {
						requireOutput(t, out, "Size: 2\tCount: 101")
					}
				}
			}
			dial, rec := measuredDial(t, certs, group)
			var mu sync.Mutex
			addresses := make(map[string]int64)
			tracked := func(network, addr string) (radix.Conn, error) {
				conn, err := dial(network, addr)
				if err == nil {
					mu.Lock()
					addresses[addr]++
					mu.Unlock()
				}
				return conn, err
			}
			cluster, err := getOSSClusterConn(fmt.Sprintf("127.0.0.1:%d", nodes[0].tlsPort), tracked, 1)
			if err != nil {
				t.Fatal(err)
			}
			defer cluster.Close()
			for i, node := range nodes {
				addr := fmt.Sprintf("127.0.0.1:%d", node.tlsPort)
				pool, err := cluster.Client(addr)
				if err != nil {
					t.Fatal(err)
				}
				forceReconnect(t, pool, node.admin, rec)
				key := getBenchKeyName(uint64(i * 16384 / len(nodes)))
				var size int
				if err := cluster.Do(radix.Cmd(&size, "ZCARD", key)); err != nil || size != 2 {
					t.Fatalf("after reconnect: size=%d err=%v", size, err)
				}
			}
			cluster.Close()
			mu.Lock()
			defer mu.Unlock()
			var physical int64
			for _, node := range nodes {
				addr := fmt.Sprintf("127.0.0.1:%d", node.tlsPort)
				if addresses[addr] < 2 {
					t.Fatalf("node did not reconnect through shared factory: %v", addresses)
				}
				physical += addresses[addr]
			}
			if len(addresses) != 3 {
				t.Fatalf("unexpected connection destinations: %v", addresses)
			}
			if s := rec.Snapshot(); s.Full != physical || s.Resumed != 0 || s.Failed != 0 {
				t.Fatalf("physical=%d TLS=%+v", physical, s)
			}
		})
	}
}

func TestCLITerminalError(t *testing.T) {
	if os.Getenv("ZBENCH_CLI_HELPER") == "1" {
		for i, arg := range os.Args {
			if arg == "--" {
				os.Args = append([]string{os.Args[0]}, os.Args[i+1:]...)
				break
			}
		}
		main()
		return
	}
	redisExecutable(t)
	certs := testCertificates(t, false)
	p := startRedis(t, certs, "X25519", false)
	if err := p.admin.Do(radix.Cmd(nil, "SET", getBenchKeyName(0), "not-a-zset")); err != nil {
		t.Fatal(err)
	}
	args := []string{"-test.run=^TestCLITerminalError$", "--"}
	args = append(args, tlsArgs(certs, p, "X25519")...)
	args = append(args, "-mode", "query", "-r", "1", "-c", "1", "-n", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(), "ZBENCH_CLI_HELPER=1")
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("terminal Redis error exited successfully: %s", output)
	}
	text := string(output)
	requireOutput(t, text, "Total Errors 1", "TLS handshakes: 1 full", "benchmark stopped:", "WRONGTYPE")
	if strings.Contains(text, "DATA RACE") {
		t.Fatalf("race in CLI subprocess: %s", text)
	}
	if strings.Index(text, "TLS handshakes:") > strings.Index(text, "benchmark stopped:") {
		t.Fatalf("TLS report must precede fatal error: %s", text)
	}
}

func TestRedisCancelledRunReports(t *testing.T) {
	redisExecutable(t)
	certs := testCertificates(t, false)
	p := startRedis(t, certs, "X25519", false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	timer := time.AfterFunc(250*time.Millisecond, cancel)
	defer timer.Stop()
	args := append(tlsArgs(certs, p, "X25519"), "-mode", "query", "-c", "1", "-n", "100", "-r", "1", "-rps", "1")
	var out bytes.Buffer
	if err := run(ctx, args, &out); err == nil {
		t.Fatalf("cancelled run succeeded: %s", &out)
	}
	requireOutput(t, out.String(), "Total Completed commands 1", "TLS handshakes: 1 full")
}
