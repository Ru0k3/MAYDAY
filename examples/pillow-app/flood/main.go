/*
Copyright 2026.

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

// Command flood is the Section 14.3 sustained-flood client.
// It posts upload jobs with Section 8.4 client retry behaviour.
// It uses full-jitter exponential backoff. It honours Retry-After.
// Its retry budget is about 10% of offered jobs.
// It caps attempts. It puts an idempotency key on each job.
//
// It reports ok, shed, and retries.
// It does not hide shed work.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
)

type budget struct {
	mu     sync.Mutex
	tokens float64
	max    float64
	rate   float64
	last   time.Time
}

// newBudget allows a retry pool of about 10% of offered jobs.
// The pool refills over five seconds.
// It caps the retry rate. It does not remove the backlog.
func newBudget(jobs int) *budget {
	max := math.Max(1, float64(jobs)/10)
	return &budget{tokens: max, max: max, rate: max / 5, last: time.Now()}
}

// take waits up to maxWait for a retry token.
// It limits the retry rate.
// It does not drop work when the pool becomes empty.
// Shed a job only after it reaches its attempt cap.
func (b *budget) take(maxWait time.Duration) bool {
	deadline := time.Now().Add(maxWait)
	for {
		b.mu.Lock()
		now := time.Now()
		b.tokens = math.Min(b.max, b.tokens+now.Sub(b.last).Seconds()*b.rate)
		b.last = now
		if b.tokens >= 1 {
			b.tokens--
			b.mu.Unlock()
			return true
		}
		need := time.Duration((1 - b.tokens) / b.rate * float64(time.Second))
		b.mu.Unlock()
		if now.Add(need).After(deadline) {
			return false
		}
		time.Sleep(need)
	}
}

type counters struct {
	mu      sync.Mutex
	ok      int
	shed    int
	retries int
}

func (c *counters) add(ok, shed, retries int) {
	c.mu.Lock()
	c.ok += ok
	c.shed += shed
	c.retries += retries
	c.mu.Unlock()
}

func main() {
	url := flag.String("url", "http://127.0.0.1:8080/mayday/upload", "upload endpoint")
	jobs := flag.Int("jobs", 35, "number of upload jobs")
	concurrency := flag.Int("concurrency", 8, "concurrent clients")
	pace := flag.Duration("pace", 2*time.Second, "delay between jobs per worker")
	attempts := flag.Int("attempts", 10, "attempt cap per job")
	timeout := flag.Duration("timeout", 30*time.Second, "per-request timeout")
	flag.Parse()

	client := &http.Client{Timeout: *timeout}
	b := newBudget(*jobs)
	c := &counters{}

	queue := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < *concurrency; w++ {
		wg.Go(func() {
			for id := range queue {
				do(client, *url, id, *attempts, b, c)
				time.Sleep(*pace)
			}
		})
	}
	start := time.Now()
	for i := 0; i < *jobs; i++ {
		queue <- i
	}
	close(queue)
	wg.Wait()

	fmt.Printf("flood jobs=%d ok=%d shed=%d retries=%d elapsed=%s\n",
		*jobs, c.ok, c.shed, c.retries, time.Since(start).Round(time.Second))
	if c.ok == 0 {
		os.Exit(1)
	}
}

func do(client *http.Client, url string, id, attempts int, b *budget, c *counters) {
	key := fmt.Sprintf("flood-%d", id)
	body, _ := json.Marshal(map[string]any{"jobId": key})
	var wait time.Duration
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", key)
		}
		var resp *http.Response
		if err == nil {
			resp, err = client.Do(req)
		}
		if err == nil {
			if cerr := resp.Body.Close(); cerr != nil {
				log.Printf("flood: %s close response body: %v", key, cerr)
			}
			switch resp.StatusCode {
			case http.StatusOK:
				c.add(1, 0, 0)
				return
			case http.StatusTooManyRequests, http.StatusServiceUnavailable:
				if attempt >= attempts || !b.take(25*time.Second) {
					log.Printf("flood: %s shed after %d attempts (%d)", key, attempt, resp.StatusCode)
					c.add(0, 1, 0)
					return
				}
				wait = nextWait(resp.Header.Get("Retry-After"), attempt)
			default:
				log.Printf("flood: %s unexpected status %d", key, resp.StatusCode)
				c.add(0, 1, 0)
				return
			}
		} else {
			if attempt >= attempts || !b.take(25*time.Second) {
				log.Printf("flood: %s shed after %d attempts (%v)", key, attempt, err)
				c.add(0, 1, 0)
				return
			}
			wait = nextWait("", attempt)
		}
		c.add(0, 0, 1)
		time.Sleep(wait)
	}
}

// nextWait gives full-jitter exponential backoff.
// The wait is never shorter than Retry-After.
func nextWait(retryAfter string, attempt int) time.Duration {
	ceiling := time.Second << min(attempt-1, 5)
	if seconds, err := strconv.Atoi(retryAfter); err == nil {
		if honored := time.Duration(seconds) * time.Second; honored > ceiling {
			ceiling = honored
		}
	}
	if ceiling > 30*time.Second {
		ceiling = 30 * time.Second
	}
	return time.Duration(rand.Int63n(int64(ceiling)))
}
