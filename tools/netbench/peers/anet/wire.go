package main

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// wireSampler follows one interface's byte counters in this process's
// network namespace (/proc/net/dev) while a message is under way, so that
// the time of the message can be split into what happened before its bytes
// went on the wire, while they did, and after (connectivity v2, 8.4, rev
// 5). In the lab the peer runs inside its side's namespace, whose eth0 is
// the side's link.
type wireSampler struct {
	dev  string
	stop chan struct{}
	done chan struct{}

	mu      sync.Mutex
	samples []wireSample
}

type wireSample struct {
	t      time.Time
	tx, rx uint64
}

// wireEvery is the sampling interval: at 100 Mbit/s a 4 MiB payload takes
// about 340 ms, so the split is good to a few milliseconds.
const wireEvery = 2 * time.Millisecond

// readDev returns the received and sent bytes of dev from /proc/net/dev.
func readDev(dev string) (rx, tx uint64, err error) {
	f, err := os.Open("/proc/net/dev")
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	return parseDev(bufio.NewScanner(f), dev)
}

func parseDev(sc *bufio.Scanner, dev string) (rx, tx uint64, err error) {
	for sc.Scan() {
		name, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok || strings.TrimSpace(name) != dev {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 9 {
			return 0, 0, fmt.Errorf("/proc/net/dev: short line for %s", dev)
		}
		if rx, err = strconv.ParseUint(f[0], 10, 64); err != nil {
			return 0, 0, err
		}
		if tx, err = strconv.ParseUint(f[8], 10, 64); err != nil {
			return 0, 0, err
		}
		return rx, tx, nil
	}
	return 0, 0, fmt.Errorf("/proc/net/dev: no interface %s", dev)
}

func startWire(dev string) (*wireSampler, error) {
	if _, _, err := readDev(dev); err != nil {
		return nil, err
	}
	w := &wireSampler{dev: dev, stop: make(chan struct{}), done: make(chan struct{})}
	w.sample()
	go func() {
		defer close(w.done)
		tk := time.NewTicker(wireEvery)
		defer tk.Stop()
		for {
			select {
			case <-w.stop:
				w.sample()
				return
			case <-tk.C:
				w.sample()
			}
		}
	}()
	return w, nil
}

func (w *wireSampler) sample() {
	rx, tx, err := readDev(w.dev)
	if err != nil {
		return
	}
	w.mu.Lock()
	w.samples = append(w.samples, wireSample{time.Now(), tx, rx})
	w.mu.Unlock()
}

func (w *wireSampler) finish() []wireSample {
	close(w.stop)
	<-w.done
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.samples
}

// wireSplit reads the samples of one message that started at t0 and was
// confirmed at end (both on the sampler's clock) with a payload of size
// bytes: the bytes sent and received until the confirmation, the moment
// the payload began to leave (64 KiB sent) and the moment it had left (the
// payload's size sent), in ms after t0; -1 where it was not seen.
func wireSplit(s []wireSample, t0, end time.Time, size int64) (tx, rx uint64, startMS, endMS float64) {
	startMS, endMS = -1, -1
	if len(s) == 0 {
		return 0, 0, startMS, endMS
	}
	base := s[0]
	for _, x := range s {
		if x.t.After(end) {
			break
		}
		tx, rx = x.tx-base.tx, x.rx-base.rx
		sent := int64(x.tx - base.tx)
		if startMS < 0 && sent >= 64<<10 {
			startMS = ms(x.t.Sub(t0))
		}
		if endMS < 0 && size > 0 && sent >= size {
			endMS = ms(x.t.Sub(t0))
		}
	}
	return tx, rx, startMS, endMS
}
