package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mediocregopher/radix/v3"
)

type options struct {
	tlsJSON                                                                         string
	host, password, mode, query, serverMetadata                                     string
	port, debug                                                                     int
	rps, seed                                                                       int64
	clients, keys, keyStart, requests, elementsMin, elementsMax, dataSize, pipeline uint64
	multi, version, replyHistogram, cluster                                         bool
	tls                                                                             tlsOptions
}

func parseOptions(args []string, out io.Writer) (options, error) {
	var o options
	f := flag.NewFlagSet("redis-zbench-go", flag.ContinueOnError)
	f.SetOutput(out)
	f.StringVar(&o.host, "h", "127.0.0.1", "Server hostname.")
	f.IntVar(&o.port, "p", 12000, "Server port.")
	f.Int64Var(&o.rps, "rps", 0, "Max rps; 0 means unlimited.")
	f.StringVar(&o.password, "a", "", "Password for Redis Auth.")
	f.Int64Var(&o.seed, "random-seed", 12345, "Random seed.")
	f.Uint64Var(&o.clients, "c", 50, "Number of clients (per node in cluster mode).")
	f.Uint64Var(&o.keys, "r", 1000000, "Keyspace length.")
	f.Uint64Var(&o.keyStart, "r-start", 0, "Keyspace start.")
	f.Uint64Var(&o.requests, "n", 10000000, "Total query requests.")
	f.IntVar(&o.debug, "debug", 0, "Client debug level.")
	f.BoolVar(&o.multi, "multi", false, "Run each query pipeline in MULTI/EXEC.")
	f.StringVar(&o.mode, "mode", "", "Benchmark mode: load or query.")
	f.Uint64Var(&o.elementsMin, "key-elements-min", 10, "Minimum elements per sorted set (inclusive).")
	f.Uint64Var(&o.elementsMax, "key-elements-max", 100, "Maximum elements per sorted set (exclusive, or equal to minimum).")
	f.Uint64Var(&o.dataSize, "d", 10, "Data size of each sorted set element.")
	f.Uint64Var(&o.pipeline, "pipeline", 1, "Redis pipeline size.")
	f.BoolVar(&o.version, "v", false, "Output version and exit.")
	f.BoolVar(&o.replyHistogram, "print-histogram", false, "Print reply histogram.")
	f.BoolVar(&o.cluster, "oss-cluster", false, "Enable OSS cluster mode.")
	f.StringVar(&o.query, "query", "zrange-byscore", "Query: zrange-byscore, zrange-byscore-rev, or zrevrangebylex.")
	f.StringVar(&o.serverMetadata, "server-metadata", "", "Operator-supplied server build, TLS library/provider, and architecture metadata.")
	f.StringVar(&o.tlsJSON, "tls-json-out", "", "Write the TLS handshake report as JSON, including partial runs.")
	f.BoolVar(&o.tls.enabled, "tls", false, "Enable verified TLS (system roots unless --cacert is supplied).")
	f.StringVar(&o.tls.ca, "cacert", "", "PEM CA bundle for server verification.")
	f.StringVar(&o.tls.cert, "cert", "", "PEM client certificate for mTLS.")
	f.StringVar(&o.tls.key, "key", "", "PEM client private key for mTLS.")
	f.StringVar(&o.tls.measurement.Groups, "tls-groups", "", "Strict TLS key exchange group, e.g. X25519 or X25519MLKEM768.")
	f.StringVar(&o.tls.measurement.Version, "tls-version", "", "Exact TLS version: TLSv1.3; empty uses Go defaults.")
	f.StringVar(&o.tls.measurement.ExpectedSuite, "tls-ciphersuites", "", "Required negotiated TLS 1.3 suite (checked after handshake).")
	f.StringVar(&o.tls.measurement.Percentiles, "tls-percentiles", "", "Comma-separated handshake percentiles; sample-aware reporting.")
	if err := f.Parse(args); err != nil {
		return o, err
	}
	if f.NArg() != 0 {
		return o, fmt.Errorf("unexpected positional arguments: %v", f.Args())
	}
	if o.version {
		return o, nil
	}
	if o.mode != "load" && o.mode != "query" {
		return o, fmt.Errorf("please specify -mode load or -mode query")
	}
	if o.query == "zrangebyscore" {
		o.query = "zrange-byscore"
	}
	if o.query != "zrange-byscore" && o.query != "zrange-byscore-rev" && o.query != "zrevrangebylex" {
		return o, fmt.Errorf("unsupported query %q", o.query)
	}
	if o.clients == 0 || o.pipeline == 0 || o.keys == 0 || (o.mode == "query" && o.requests == 0) {
		return o, fmt.Errorf("clients, pipeline, keyspace, and query requests must be positive")
	}
	if o.keys > math.MaxInt64 || o.keyStart > math.MaxUint64-o.keys || o.clients > math.MaxInt32 || o.pipeline > math.MaxInt32 || o.elementsMax > math.MaxInt32 || o.dataSize > math.MaxInt32 {
		return o, fmt.Errorf("workload dimensions are too large")
	}
	if o.elementsMin == 0 || o.elementsMax < o.elementsMin || o.dataSize == 0 || o.rps < 0 || o.port < 1 || o.port > 65535 {
		return o, fmt.Errorf("invalid element range, data size, RPS, or port")
	}
	return o, nil
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, args []string, out io.Writer) (runErr error) {
	o, err := parseOptions(args, out)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	dirty := ""
	if toolGitDirty() {
		dirty = "-dirty"
	}
	fmt.Fprintf(out, "redis-zbench-go (git_sha1:%s%s)\n", toolGitSHA1(), dirty)
	if o.version {
		return nil
	}
	cfg, recorder, err := o.tls.configure()
	if err != nil {
		return fmt.Errorf("TLS configuration: %w", err)
	}
	if o.tlsJSON != "" {
		if recorder == nil {
			return errors.New("--tls-json-out requires --tls")
		}
		file, err := os.OpenFile(o.tlsJSON, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer func() { runErr = errors.Join(runErr, json.NewEncoder(file).Encode(recorder.Snapshot()), file.Close()) }()
	}
	if recorder != nil {
		defer recorder.Print(out)
		if o.serverMetadata == "" {
			fmt.Fprintln(out, "Server TLS library/provider: unavailable via standard Redis INFO; supply --server-metadata.")
		} else {
			fmt.Fprintf(out, "Server metadata (operator supplied): %s\n", o.serverMetadata)
		}
		fmt.Fprintf(out, "TLS environment: toolchain=%s os=%s arch=%s crypto=Go-crypto/tls session_cache=disabled\n", runtime.Version(), runtime.GOOS, runtime.GOARCH)
		if build, ok := debug.ReadBuildInfo(); ok {
			for _, dep := range build.Deps {
				if dep.Path == "github.com/mediocregopher/radix/v3" {
					fmt.Fprintf(out, "Redis client: %s %s\n", dep.Path, dep.Version)
				}
			}
		}
	}
	fmt.Fprintf(out, "Workload: mode=%s query=%s clients=%d pipeline=%d multi=%t cluster=%t keys=%d key_start=%d requests=%d elements_min=%d elements_max=%d data_size=%d rps=%d seed=%d endpoint=%s\n", o.mode, o.query, o.clients, o.pipeline, o.multi, o.cluster, o.keys, o.keyStart, o.requests, o.elementsMin, o.elementsMax, o.dataSize, o.rps, o.seed, net.JoinHostPort(o.host, strconv.Itoa(o.port)))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dial := newConnFunc(ctx, o.password, cfg, recorder, &net.Dialer{Timeout: 10 * time.Second})
	addr := net.JoinHostPort(o.host, strconv.Itoa(o.port))
	var client radix.Client
	if o.cluster {
		client, err = getOSSClusterConn(addr, dial, o.clients)
	} else {
		client, err = getStandaloneConn(addr, dial, o.clients)
	}
	if err != nil {
		return fmt.Errorf("creating Redis client: %w", err)
	}
	defer client.Close()
	if recorder != nil {
		if cluster, ok := client.(*radix.Cluster); ok {
			for _, node := range cluster.Topo() {
				if p, err := cluster.Client(node.Addr); err == nil {
					printServerInfo(out, node.Addr, p)
				}
			}
		} else {
			printServerInfo(out, addr, client)
		}
	}
	stats := newWorkloadStats()
	start := time.Now()
	err = runWorkload(ctx, cancel, client, o, stats, out)
	stats.print(out, o, time.Since(start))
	if err != nil {
		return fmt.Errorf("benchmark stopped: %w", err)
	}
	return nil
}

func printServerInfo(out io.Writer, addr string, client radix.Client) {
	var info string
	if err := client.Do(radix.Cmd(&info, "INFO", "server")); err != nil {
		fmt.Fprintf(out, "Redis server %s: metadata unavailable (%v)\n", addr, err)
		return
	}
	fmt.Fprintf(out, "Redis server %s:", addr)
	for _, line := range strings.Split(info, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "redis_version:") || strings.HasPrefix(line, "redis_git_sha1:") || strings.HasPrefix(line, "redis_build_id:") || strings.HasPrefix(line, "os:") || strings.HasPrefix(line, "arch_bits:") || strings.HasPrefix(line, "gcc_version:") || strings.HasPrefix(line, "openssl_version:") {
			fmt.Fprintf(out, " %s", line)
		}
	}
	fmt.Fprintln(out)
}

func getBenchKeyName(keypos uint64) string {
	return fmt.Sprintf("zbench:{%s}:%d", crc16_slot_table[keypos%crc16_num_slots], keypos)
}
