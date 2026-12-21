// Command producer simulates YouTube view events. It writes JSON events
// {"videoId": "...", "ts": "..."} to Kafka, keyed by videoId so each video
// always lands on the same partition, as the article assumes.
//
// Video popularity follows a Zipf distribution so a clear top-K emerges.
// On start it can backfill BACKFILL_MINUTES of history (time-ordered) so the
// "previous hour" window has data straight away, then it emits live traffic
// at RATE events/sec.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math/rand"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/segmentio/kafka-go"

	"topk/internal/topk"
)

// tsLayout matches Flink's JSON ISO-8601 format for TIMESTAMP(3).
const tsLayout = "2006-01-02T15:04:05.000"

type event struct {
	VideoID string `json:"videoId"`
	TS      string `json:"ts"`
}

type producer struct {
	w    *kafka.Writer
	rng  *rand.Rand
	zipf *rand.Zipf
}

func main() {
	brokers := strings.Split(topk.Env("KAFKA_BROKERS", "localhost:19092"), ",")
	topic := topk.Env("TOPIC", "view-events")
	numVideos := topk.EnvInt("NUM_VIDEOS", 10000)
	rate := topk.EnvInt("RATE", 2000)
	backfillMinutes := topk.EnvInt("BACKFILL_MINUTES", 120)
	backfillPerMinute := topk.EnvInt("BACKFILL_PER_MINUTE", 5000)
	zipfS := float64(topk.EnvInt("ZIPF_S_X100", 110)) / 100 // skew; must be > 1

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	p := &producer{
		w: &kafka.Writer{
			Addr:         kafka.TCP(brokers...),
			Topic:        topic,
			Balancer:     &kafka.Murmur2Balancer{}, // same partitioning as Java clients
			BatchSize:    5000,
			BatchTimeout: 20 * time.Millisecond,
			RequiredAcks: kafka.RequireOne,
		},
		rng:  rng,
		zipf: rand.NewZipf(rng, zipfS, 1, uint64(numVideos-1)),
	}
	defer p.w.Close()

	if backfillMinutes > 0 {
		// Only backfill into an empty topic, so a restarted producer doesn't
		// inject the same stretch of history a second time.
		n, err := topicMessageCount(ctx, brokers[0], topic)
		switch {
		case err != nil:
			log.Fatalf("inspect topic: %v", err)
		case n > 0:
			log.Printf("topic %s already has %d messages; skipping backfill", topic, n)
		default:
			if err := p.backfill(ctx, backfillMinutes, backfillPerMinute); err != nil {
				log.Fatalf("backfill: %v", err)
			}
		}
	}
	if err := p.live(ctx, rate); err != nil && ctx.Err() == nil {
		log.Fatalf("live: %v", err)
	}
	log.Print("producer stopped")
}

// topicMessageCount returns the sum of the latest offsets across partitions.
func topicMessageCount(ctx context.Context, broker, topic string) (int64, error) {
	conn, err := kafka.DialContext(ctx, "tcp", broker)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	parts, err := conn.ReadPartitions(topic)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, pt := range parts {
		lc, err := kafka.DialLeader(ctx, "tcp", broker, topic, pt.ID)
		if err != nil {
			return 0, err
		}
		last, err := lc.ReadLastOffset()
		lc.Close()
		if err != nil {
			return 0, err
		}
		total += last
	}
	return total, nil
}

func (p *producer) message(ts time.Time) kafka.Message {
	id := fmt.Sprintf("vid_%05d", p.zipf.Uint64())
	b, _ := json.Marshal(event{VideoID: id, TS: ts.UTC().Format(tsLayout)})
	return kafka.Message{Key: []byte(id), Value: b}
}

// backfill emits perMinute events for each of the last `minutes` minutes,
// in timestamp order, so Flink's watermark advances cleanly through history.
func (p *producer) backfill(ctx context.Context, minutes, perMinute int) error {
	start := time.Now().UTC().Truncate(time.Minute).Add(-time.Duration(minutes) * time.Minute)
	log.Printf("backfilling %d minutes x %d events from %s", minutes, perMinute, start.Format(time.RFC3339))
	msgs := make([]kafka.Message, perMinute)
	offsets := make([]int, perMinute)
	for m := 0; m < minutes; m++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		minute := start.Add(time.Duration(m) * time.Minute)
		for i := range offsets {
			offsets[i] = p.rng.Intn(int(time.Minute / time.Millisecond))
		}
		sort.Ints(offsets)
		for i, off := range offsets {
			msgs[i] = p.message(minute.Add(time.Duration(off) * time.Millisecond))
		}
		if err := p.w.WriteMessages(ctx, msgs...); err != nil {
			return err
		}
		if (m+1)%10 == 0 || m+1 == minutes {
			log.Printf("backfilled %d/%d minutes", m+1, minutes)
		}
	}
	return nil
}

// live emits `rate` events/sec stamped with the current time, in 10 ticks/sec.
func (p *producer) live(ctx context.Context, rate int) error {
	log.Printf("emitting live traffic at %d events/sec", rate)
	perTick := max(rate/10, 1)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	msgs := make([]kafka.Message, perTick)
	sent, lastLog := 0, time.Now()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
		now := time.Now()
		for i := range msgs {
			msgs[i] = p.message(now)
		}
		if err := p.w.WriteMessages(ctx, msgs...); err != nil {
			return err
		}
		sent += len(msgs)
		if time.Since(lastLog) >= 30*time.Second {
			log.Printf("sent %d live events", sent)
			lastLog = time.Now()
		}
	}
}
