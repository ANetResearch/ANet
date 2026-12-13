package main

import (
	"bufio"
	"strings"
	"testing"
	"time"
)

func TestParseDev(t *testing.T) {
	const dev = `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 9000      10    0    0    0     0          0         0     9000      10    0    0    0     0       0          0
  eth0: 123456    100    0    0    0     0          0         0   654321     200    0    0    0     0       0          0
`
	rx, tx, err := parseDev(bufio.NewScanner(strings.NewReader(dev)), "eth0")
	if err != nil || rx != 123456 || tx != 654321 {
		t.Fatalf("%d %d %v", rx, tx, err)
	}
	if _, _, err := parseDev(bufio.NewScanner(strings.NewReader(dev)), "eth9"); err == nil {
		t.Fatal("a missing interface was found")
	}
}

func TestWireSplit(t *testing.T) {
	t0 := time.Unix(1000, 0)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	s := []wireSample{
		{at(0), 1000, 500}, {at(10), 2000, 600}, // a poll
		{at(50), 1000 + 100<<10, 900},         // the payload begins
		{at(300), 1000 + 4<<20 + 9000, 5000},  // it has left
		{at(400), 1000 + 4<<20 + 9500, 5200},  // the dack
		{at(900), 1000 + 4<<20 + 20000, 6000}, // after the confirmation
	}
	tx, rx, s0, s1 := wireSplit(s, t0, at(400), 4<<20)
	if tx != 4<<20+9500 || rx != 4700 || s0 != 50 || s1 != 300 {
		t.Fatalf("tx %d rx %d start %v end %v", tx, rx, s0, s1)
	}
	if _, _, s0, s1 := wireSplit(s[:2], t0, at(400), 4<<20); s0 != -1 || s1 != -1 {
		t.Fatal("a payload was seen in a poll")
	}
	if tx, _, _, _ := wireSplit(nil, t0, at(1), 1); tx != 0 {
		t.Fatal("no samples")
	}
}
