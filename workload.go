package main

import (
	"context"
	"fmt"
	"io"
	"math/rand"
	"sort"
	"sync"
	"time"

	hdrhistogram "github.com/HdrHistogram/hdrhistogram-go"
	"github.com/mediocregopher/radix/v3"
	"golang.org/x/time/rate"
)

const charset = "abcdefghijklmnopqrstuvwxyz"

func stringWithCharset(length int, charset string, r *rand.Rand) string {
	b := make([]byte, length)
	for i := range b {
		b[i] = charset[r.Intn(len(charset))]
	}
	return string(b)
}

type workloadStats struct {
	mu                                 sync.Mutex
	issued, commands, elements, errors uint64
	latencies                          *hdrhistogram.Histogram
	replies                            map[int]uint64
}

func newWorkloadStats() *workloadStats {
	return &workloadStats{latencies: hdrhistogram.New(1, 90000000, 3), replies: make(map[int]uint64)}
}

func (s *workloadStats) print(out io.Writer, o options, elapsed time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Fprintf(out, "\n#################################################\nTotal Duration %.3f Seconds\nTotal Issued commands %d\nTotal Completed commands %d\nTotal Errors %d\nThroughput summary: %.0f requests per second\n", elapsed.Seconds(), s.issued, s.commands, s.errors, float64(s.commands)/elapsed.Seconds())
	if o.mode == "load" && s.commands > 0 {
		fmt.Fprintf(out, "Average newly added elements %.0f\n", float64(s.elements)/float64(s.commands))
	}
	fmt.Fprintf(out, "Latency summary (msec per pipeline):\n    %9s %9s %9s\n    %9.3f %9.3f %9.3f\n", "p50", "p95", "p99", float64(s.latencies.ValueAtQuantile(50))/1000, float64(s.latencies.ValueAtQuantile(95))/1000, float64(s.latencies.ValueAtQuantile(99))/1000)
	if o.mode == "query" && o.replyHistogram {
		var sizes []int
		for size := range s.replies {
			sizes = append(sizes, size)
		}
		sort.Ints(sizes)
		var total uint64
		for _, size := range sizes {
			fmt.Fprintf(out, "Size: %d\tCount: %d\n", size, s.replies[size])
			total += s.replies[size]
		}
		fmt.Fprintf(out, "Total processed replies %d\n", total)
	}
}

func runWorkload(ctx context.Context, cancel context.CancelFunc, client radix.Client, o options, stats *workloadStats, out io.Writer) error {
	total := o.requests
	if o.mode == "load" {
		total = o.keys
	}
	limit := rate.Inf
	if o.rps > 0 {
		limit = rate.Limit(o.rps)
	}
	limiter := rate.NewLimiter(limit, int(o.pipeline*o.clients))
	errors := make(chan error, o.clients)
	for id := uint64(0); id < o.clients; id++ {
		count := total / o.clients
		start := id*count + min(id, total%o.clients)
		if id < total%o.clients {
			count++
		}
		go func(id, start, count uint64) {
			errors <- runWorker(ctx, client, o, start, count, o.seed+int64(id)+1, limiter, stats)
		}(id, start, count)
	}
	var firstErr error
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for remaining := o.clients; remaining > 0; {
		select {
		case err := <-errors:
			remaining--
			if err != nil && firstErr == nil {
				firstErr = err
				cancel()
			}
		case <-tick.C:
			stats.mu.Lock()
			fmt.Fprintf(out, "Completed commands: %d/%d; Redis/action errors: %d\n", stats.commands, total, stats.errors)
			stats.mu.Unlock()
		}
	}
	return firstErr
}

// A slot-major load keeps every cluster pipeline in one slot; Radix rejects
// cross-slot pipelines even when the individual ZADD commands are independent.
func loadKey(index uint64, o options) uint64 {
	if !o.cluster {
		return o.keyStart + index
	}
	slots := min(o.keys, uint64(crc16_num_slots))
	depth, extra := o.keys/slots, o.keys%slots
	first := extra * (depth + 1)
	if index < first {
		return o.keyStart + index/(depth+1) + index%(depth+1)*slots
	}
	index -= first
	return o.keyStart + extra + index/depth + index%depth*slots
}

func runWorker(ctx context.Context, client radix.Client, o options, start, count uint64, seed int64, limiter *rate.Limiter, stats *workloadStats) error {
	r := rand.New(rand.NewSource(seed))
	for done := uint64(0); done < count; {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch := min(o.pipeline, count-done)
		if o.mode == "load" && o.cluster {
			slot := loadKey(start+done, o) % crc16_num_slots
			for j := uint64(1); j < batch; j++ {
				if loadKey(start+done+j, o)%crc16_num_slots != slot {
					batch = j
					break
				}
			}
		}
		if err := limiter.WaitN(ctx, int(batch)); err != nil {
			return err
		}
		cmds := make([]radix.CmdAction, batch)
		replies := make([][]string, batch)
		added := make([]uint64, batch)
		var queryIndex uint64
		if o.mode == "query" {
			queryIndex = uint64(r.Int63n(int64(o.keys)))
		}
		var firstKey string
		for j := uint64(0); j < batch; j++ {
			if o.mode == "load" {
				key := getBenchKeyName(loadKey(start+done+j, o))
				n := o.elementsMin
				if o.elementsMax > n {
					n += uint64(r.Int63n(int64(o.elementsMax - n)))
				}
				args := []string{key}
				for k := uint64(0); k < n; k++ {
					args = append(args, fmt.Sprintf("%f", r.Float32()), stringWithCharset(int(o.dataSize), charset, r))
				}
				cmds[j] = radix.Cmd(&added[j], "ZADD", args...)
				continue
			}
			slot := queryIndex % crc16_num_slots
			depth := (o.keys-1-slot)/crc16_num_slots + 1
			key := getBenchKeyName(o.keyStart + slot + (queryIndex/crc16_num_slots+j)%depth*crc16_num_slots)
			if j == 0 {
				firstKey = key
			}
			var receiver interface{} = &replies[j]
			if o.multi {
				receiver = nil // Queued responses are strings; EXEC supplies the arrays.
			}
			switch o.query {
			case "zrange-byscore":
				cmds[j] = radix.Cmd(receiver, "ZRANGE", key, "0", "1", "BYSCORE")
			case "zrange-byscore-rev":
				cmds[j] = radix.Cmd(receiver, "ZREVRANGEBYSCORE", key, "1", "0")
			case "zrevrangebylex":
				cmds[j] = radix.Cmd(receiver, "ZREVRANGEBYLEX", key, fmt.Sprintf("[%c", charset[r.Intn(len(charset))]), "-")
			}
		}
		var action radix.Action = radix.Pipeline(cmds...)
		if o.mode == "query" && o.multi {
			transaction := make([]radix.CmdAction, 0, len(cmds)+2)
			transaction = append(transaction, radix.Cmd(nil, "MULTI"))
			transaction = append(transaction, cmds...)
			transaction = append(transaction, radix.Cmd(&replies, "EXEC"))
			action = radix.WithConn(firstKey, func(conn radix.Conn) error {
				err := conn.Do(radix.Pipeline(transaction...))
				if err != nil {
					// An interrupted transaction must never return to the pool.
					conn.Close()
				}
				return err
			})
		}
		stats.mu.Lock()
		stats.issued += batch
		stats.mu.Unlock()
		begin := time.Now()
		err := client.Do(action)
		elapsed := time.Since(begin)
		stats.mu.Lock()
		if err != nil {
			stats.errors++
			stats.mu.Unlock()
			return fmt.Errorf("Redis %s pipeline (%d commands): %w", o.mode, batch, err)
		}
		stats.commands += batch
		for _, n := range added {
			stats.elements += n
		}
		if o.mode == "query" {
			for _, reply := range replies {
				stats.replies[len(reply)]++
			}
		}
		err = stats.latencies.RecordValue(max(1, elapsed.Microseconds()))
		stats.mu.Unlock()
		if err != nil {
			return fmt.Errorf("recording command latency: %w", err)
		}
		done += batch
	}
	return nil
}
