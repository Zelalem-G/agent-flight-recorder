// Command loadtest measures what AFR costs, against the built-in mock LLM on
// the same machine. It builds afr and runs it as separate processes, the way a
// user does. From the repository root:
//
//	go run ./tools/loadtest
//
// It prints Markdown tables. Every cell is the median of the runs, with the
// lowest and highest run in brackets. Latencies are rounded up and
// requests per second are rounded down.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func main() {
	runs := flag.Int("runs", 5, "how often to repeat every measurement")
	latencyN := flag.Int("latency-requests", 1000, "requests per target and run, for latency")
	loadN := flag.Int("load-requests", 2000, "requests per run, for throughput")
	flag.Parse()
	if err := run(os.Stdout, *runs, *latencyN, *loadN); err != nil {
		fmt.Fprintln(os.Stderr, "loadtest:", err)
		os.Exit(1)
	}
}

func run(out io.Writer, runs, latencyN, loadN int) error {
	if runs < 1 || latencyN < 1 || loadN < 1 {
		return errors.New("all counts must be at least 1")
	}
	dir, err := os.MkdirTemp("", "afr-loadtest-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	b := &bench{dir: dir, afr: filepath.Join(dir, "afr.exe")}
	if msg, err := exec.Command("go", "build", "-o", b.afr, "./cmd/afr").CombinedOutput(); err != nil {
		return fmt.Errorf("go build: %w\n%s", err, msg)
	}

	mock, err := b.start("/health", "mock", "-chunk-delay", "0s", "-addr")
	if err != nil {
		return err
	}
	defer mock.stop()
	b.config = filepath.Join(dir, "afr.yaml")
	yaml := "listen: 127.0.0.1:0\nroutes:\n  - {name: mock, prefix: /mock, upstream: \"" + mock.url + "\"}\n"
	if err := os.WriteFile(b.config, []byte(yaml), 0o600); err != nil {
		return err
	}

	fmt.Fprintf(out, "%s %s/%s, %d logical CPUs. Request %d bytes, response %d bytes.\n",
		runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), len(requestBody(0)), b.responseSize(mock.url))
	if err := b.latency(out, mock.url, runs, latencyN); err != nil {
		return err
	}
	return b.throughput(out, mock.url, runs, loadN)
}

type bench struct {
	dir, afr, config string
	dbs              int
}

func (b *bench) newDB() string {
	b.dbs++
	return filepath.Join(b.dir, fmt.Sprintf("run-%d.db", b.dbs))
}

// ---- Latency: one request at a time ----

// latency measures the targets in short alternating blocks, so that a slow
// moment of the machine affects them all alike. Inside a block the requests
// follow each other without a pause. That matters: afr saves a recording just
// after the client has its answer, so the cost shows up in the next request.
func (b *bench) latency(out io.Writer, direct string, runs, n int) error {
	names := []string{"direct", "pass-through (-no-record)", "record"}
	cuts := []float64{50, 95, 99}
	got := make([][][]float64, len(names)) // target, cut, run
	for i := range got {
		got[i] = make([][]float64, len(cuts))
	}
	for range runs {
		pass, err := b.start("/_afr/health", "record", "-config", b.config, "-no-record", "-listen")
		if err != nil {
			return err
		}
		rec, err := b.start("/_afr/health", "record", "-config", b.config, "-db", b.newDB(), "-listen")
		if err != nil {
			pass.stop()
			return err
		}
		urls := []string{direct, pass.url + "/mock", rec.url + "/mock"}
		samples, err := inBlocks(urls, n)
		pass.stop()
		rec.stop()
		if err != nil {
			return err
		}
		for t := range names {
			slices.Sort(samples[t])
			for c, cut := range cuts {
				got[t][c] = append(got[t][c], percentile(samples[t], cut))
			}
		}
	}

	fmt.Fprintf(out, "\nLatency in ms, one request at a time (%d runs of %d requests per target)\n\n", runs, n)
	fmt.Fprintln(out, "| | p50 | p95 | p99 |\n|---|---|---|---|")
	for t, name := range names {
		fmt.Fprintf(out, "| %s | %s | %s | %s |\n", name, spreadMS(got[t][0]), spreadMS(got[t][1]), spreadMS(got[t][2]))
	}
	for t, name := range names[1:] {
		row := make([]string, len(cuts))
		for c := range cuts {
			added := make([]float64, runs)
			for r := range runs {
				added[r] = got[t+1][c][r] - got[0][c][r]
			}
			row[c] = spreadMS(added)
		}
		fmt.Fprintf(out, "| **added by %s** | %s |\n", name, strings.Join(row, " | "))
	}
	return nil
}

func inBlocks(urls []string, n int) ([][]float64, error) {
	const block, warmup = 100, 20
	samples := make([][]float64, len(urls))
	for round := 0; len(samples[len(urls)-1]) < n || len(samples[0]) < n; round++ {
		for k := range urls {
			t := (round + k) % len(urls) // no target always goes first
			client := newClient()
			for i := range warmup + block {
				body := requestBody(round*(warmup+block) + i)
				start := now()
				if err := send(client, urls[t], body); err != nil {
					return nil, err
				}
				if took := since(start); i >= warmup && len(samples[t]) < n {
					samples[t] = append(samples[t], float64(took)/float64(time.Millisecond))
				}
			}
			client.CloseIdleConnections()
			time.Sleep(20 * time.Millisecond) // the last recording is saved
		}
	}
	return samples, nil
}

// ---- Throughput: many requests at a time ----

// throughput sends n different requests, first to the mock itself, then
// through record, then to a replay of what was just recorded.
func (b *bench) throughput(out io.Writer, direct string, runs, n int) error {
	levels := []int{1, 10, 50}
	names := []string{"mock alone, no AFR", "record", "replay"}
	got := make([][][]float64, len(names))
	for i := range got {
		got[i] = make([][]float64, len(levels))
	}
	for range runs {
		for l, workers := range levels {
			rps, err := load(direct, direct+"/health", workers, n)
			if err != nil {
				return err
			}
			got[0][l] = append(got[0][l], rps)

			db := b.newDB()
			for m, args := range [][]string{
				{"record", "-config", b.config, "-db", db, "-session", "load", "-listen"},
				{"replay", "-config", b.config, "-db", db, "-session", "load", "-listen"},
			} {
				p, err := b.start("/_afr/health", args...)
				if err != nil {
					return err
				}
				rps, err := load(p.url+"/mock", p.url+"/_afr/health", workers, n)
				p.stop()
				if err != nil {
					return fmt.Errorf("%s with %d workers: %w", args[0], workers, err)
				}
				got[m+1][l] = append(got[m+1][l], rps)
			}
			_ = os.Remove(db)
		}
	}
	fmt.Fprintf(out, "\nRequests per second (%d runs of %d requests)\n\n", runs, n)
	fmt.Fprintln(out, "| Concurrency | 1 | 10 | 50 |\n|---|---|---|---|")
	for t, name := range names {
		fmt.Fprintf(out, "| %s | %s | %s | %s |\n", name, spreadRPS(got[t][0]), spreadRPS(got[t][1]), spreadRPS(got[t][2]))
	}
	return nil
}

// load returns the requests per second of n requests sent by some workers. Any
// answer but a 200 is an error, so a replay that misses cannot look fast.
//
// Every worker has one connection. Its last act is a health check on it, which
// afr cannot answer before it has saved that connection's last recording. So
// the time includes every write.
func load(url, health string, workers, n int) (float64, error) {
	var next atomic.Int64
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	start := now()
	for range workers {
		wg.Go(func() {
			client := newClient()
			defer client.CloseIdleConnections()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					resp, err := client.Get(health)
					if err != nil {
						errs <- err
						return
					}
					resp.Body.Close()
					return
				}
				if err := send(client, url, requestBody(i)); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Wait()
	took := since(start)
	close(errs)
	if err := <-errs; err != nil {
		return 0, err
	}
	return float64(n) / took.Seconds(), nil
}

// ---- Requests ----

// newClient returns a client that ignores HTTP_PROXY and, used by one goroutine,
// keeps to one connection.
func newClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{}}
}

// requestBody is a small agent turn: a system prompt and a question, different
// for every i.
func requestBody(i int) []byte {
	system := strings.Repeat("You are a careful assistant. Use the tools you are given. ", 16)
	return fmt.Appendf(nil, `{"model":"mock-gpt","temperature":0,"messages":[{"role":"system","content":"%s"},{"role":"user","content":"Question number %06d: what is the weather in Paris?"}]}`, system, i)
}

func send(client *http.Client, base string, body []byte) error {
	resp, err := client.Post(base+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d from %s", resp.StatusCode, base)
	}
	return nil
}

func (b *bench) responseSize(url string) int {
	resp, err := http.Post(url+"/v1/chat/completions", "application/json", bytes.NewReader(requestBody(0)))
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return len(body)
}

// ---- Processes ----

type process struct {
	cmd *exec.Cmd
	log *os.File
	url string
}

// start runs afr with args followed by a free address, and waits until the
// health path answers. Logs go to a file, as they would in CI.
func (b *bench) start(health string, args ...string) (*process, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	addr := ln.Addr().String()
	ln.Close()
	log, err := os.CreateTemp(b.dir, "log-*.txt")
	if err != nil {
		return nil, err
	}
	p := &process{cmd: exec.Command(b.afr, append(args, addr)...), log: log, url: "http://" + addr}
	p.cmd.Stderr = log
	if err := p.cmd.Start(); err != nil {
		log.Close()
		return nil, err
	}
	for range 200 {
		if resp, err := http.Get(p.url + health); err == nil {
			resp.Body.Close()
			return p, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	p.stop()
	text, _ := os.ReadFile(log.Name())
	return nil, fmt.Errorf("afr %s did not start:\n%s", args[0], text)
}

// stop kills the process. The callers make sure that every recording is saved.
func (p *process) stop() {
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait()
	p.log.Close()
}

// ---- Numbers ----

// percentile is the nearest rank in sorted values, so always a measured one.
func percentile(sorted []float64, p float64) float64 {
	return sorted[max(int(math.Ceil(p/100*float64(len(sorted)))), 1)-1]
}

// spread is the median, lowest and highest of the runs. With an even number of
// runs the median is the worse of the middle two, as told by higherIsWorse.
func spread(values []float64, higherIsWorse bool) (median, low, high float64) {
	s := slices.Sorted(slices.Values(values))
	middle := (len(s) - 1) / 2
	if higherIsWorse {
		middle = len(s) / 2
	}
	return s[middle], s[0], s[len(s)-1]
}

func spreadMS(values []float64) string {
	up := func(v float64) float64 { return math.Ceil(v*100-1e-9) / 100 }
	m, lo, hi := spread(values, true)
	return fmt.Sprintf("%.2f (%.2f to %.2f)", up(m), up(lo), up(hi))
}

func spreadRPS(values []float64) string {
	m, lo, hi := spread(values, false)
	return fmt.Sprintf("%.0f (%.0f to %.0f)", math.Floor(m), math.Floor(lo), math.Floor(hi))
}
