package shim

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guyue625/visionshim/internal/adapter"
	"github.com/guyue625/visionshim/internal/cache"
	"github.com/guyue625/visionshim/internal/vision"
)

// recordingDescriber remembers which images it was asked about.
type recordingDescriber struct {
	mu   sync.Mutex
	seen []string
}

func (r *recordingDescriber) Describe(ctx context.Context, img vision.Image) (string, error) {
	r.mu.Lock()
	r.seen = append(r.seen, string(img.Data))
	r.mu.Unlock()
	return "described:" + string(img.Data), nil
}

func (r *recordingDescriber) images() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.seen))
	copy(out, r.seen)
	return out
}

// blockingDescriber waits for ctx to expire. It honors ctx, which every
// Describer implementation is required to do.
type blockingDescriber struct {
	started atomic.Int64
}

func (b *blockingDescriber) Describe(ctx context.Context, img vision.Image) (string, error) {
	b.started.Add(1)
	<-ctx.Done()
	return "", ctx.Err()
}

// trackingDescriber measures peak concurrency.
type trackingDescriber struct {
	inFlight atomic.Int64
	peak     atomic.Int64
}

func (t *trackingDescriber) Describe(ctx context.Context, img vision.Image) (string, error) {
	current := t.inFlight.Add(1)
	for {
		peak := t.peak.Load()
		if current <= peak || t.peak.CompareAndSwap(peak, current) {
			break
		}
	}
	time.Sleep(20 * time.Millisecond)
	t.inFlight.Add(-1)
	return "described:" + string(img.Data), nil
}

func TestCapKeepsTheLastImages(t *testing.T) {
	d := &recordingDescriber{}
	sh := newTestShim(d, func(o *Options) { o.MaxImages = 2 })

	result := sh.Process(context.Background(), adapter.OpenAI{},
		openAIBody("IMG1", "IMG2", "IMG3", "IMG4", "IMG5"))

	// The last two are the ones closest to what the user just asked about.
	seen := d.images()
	if len(seen) != 2 {
		t.Fatalf("describer saw %v, want exactly 2 calls", seen)
	}
	wantSeen := map[string]bool{"IMG4": true, "IMG5": true}
	for _, image := range seen {
		if !wantSeen[image] {
			t.Errorf("describer saw %q; the cap must keep the LAST images, not the first", image)
		}
	}

	texts := extractTexts(t, result.Body)
	// texts[0] is the original "look" text; images follow in document order.
	if len(texts) != 6 {
		t.Fatalf("texts = %v, want 6 entries", texts)
	}
	for i := 1; i <= 3; i++ {
		if !strings.Contains(texts[i], "图片未解析") {
			t.Errorf("texts[%d] = %q, want a skipped placeholder", i, texts[i])
		}
		if strings.Contains(texts[i], "失败") {
			t.Errorf("texts[%d] = %q: a skipped image must not be reported as a failure", i, texts[i])
		}
	}
	if texts[4] != "described:IMG4" {
		t.Errorf("texts[4] = %q, want described:IMG4", texts[4])
	}
	if texts[5] != "described:IMG5" {
		t.Errorf("texts[5] = %q, want described:IMG5", texts[5])
	}
}

func TestCacheHitsDoNotConsumeBudget(t *testing.T) {
	// The turn-nine scenario from the design doc: eight images already described
	// in earlier turns, plus one the user just pasted, with max_images = 8.
	c := cache.New(64)
	history := []string{"H1", "H2", "H3", "H4", "H5", "H6", "H7", "H8"}

	warm := &recordingDescriber{}
	shWarm := newTestShim(warm, func(o *Options) {
		o.Cache = c
		o.MaxImages = 8
	})
	shWarm.Process(context.Background(), adapter.OpenAI{}, openAIBody(history...))
	if got := len(warm.images()); got != 8 {
		t.Fatalf("warm-up made %d calls, want 8", got)
	}

	fresh := &recordingDescriber{}
	shNext := newTestShim(fresh, func(o *Options) {
		o.Cache = c
		o.MaxImages = 8
	})
	result := shNext.Process(context.Background(), adapter.OpenAI{},
		openAIBody(append(append([]string{}, history...), "NEW")...))

	seen := fresh.images()
	if len(seen) != 1 || seen[0] != "NEW" {
		t.Fatalf("describer saw %v, want exactly [NEW]: cache hits must not consume the cap", seen)
	}

	texts := extractTexts(t, result.Body)
	last := texts[len(texts)-1]
	if last != "described:NEW" {
		t.Errorf("last text = %q, want the new image described", last)
	}
	for i, text := range texts {
		if strings.Contains(text, "未解析") {
			t.Errorf("texts[%d] = %q: nothing should have been skipped here", i, text)
		}
	}
}

func TestSharedBudgetDoesNotStack(t *testing.T) {
	d := &blockingDescriber{}
	sh := newTestShim(d, func(o *Options) {
		o.MaxImages = 6
		o.Concurrency = 2
		o.Timeout = 150 * time.Millisecond
	})

	start := time.Now()
	result := sh.Process(context.Background(), adapter.OpenAI{},
		openAIBody("A", "B", "C", "D", "E", "F"))
	elapsed := time.Since(start)

	// Six images at concurrency two would be three batches. With a per-call
	// timeout that is ~450ms; with one shared deadline it is ~150ms.
	if elapsed > 400*time.Millisecond {
		t.Errorf("took %v; the budget must cover the whole phase, not each call", elapsed)
	}
	if !result.Rewritten {
		t.Fatal("the body must still be rewritten with placeholders")
	}
	texts := extractTexts(t, result.Body)
	for i := 1; i < len(texts); i++ {
		if !strings.Contains(texts[i], "图片解析失败") {
			t.Errorf("texts[%d] = %q, want a failure placeholder after the budget expired", i, texts[i])
		}
	}
}

func TestConcurrencyIsCapped(t *testing.T) {
	d := &trackingDescriber{}
	sh := newTestShim(d, func(o *Options) {
		o.MaxImages = 8
		o.Concurrency = 2
	})

	sh.Process(context.Background(), adapter.OpenAI{},
		openAIBody("A", "B", "C", "D", "E", "F"))

	if peak := d.peak.Load(); peak > 2 {
		t.Errorf("peak in-flight = %d, want at most 2", peak)
	}
}

func TestBudgetDoesNotApplyWhenEverythingIsCached(t *testing.T) {
	// No vision calls means the phase should not wait on a deadline at all.
	c := cache.New(64)
	warm := &recordingDescriber{}
	shWarm := newTestShim(warm, func(o *Options) { o.Cache = c })
	shWarm.Process(context.Background(), adapter.OpenAI{}, openAIBody("X"))

	blocked := &blockingDescriber{}
	sh := newTestShim(blocked, func(o *Options) {
		o.Cache = c
		o.Timeout = 2 * time.Second
	})

	start := time.Now()
	sh.Process(context.Background(), adapter.OpenAI{}, openAIBody("X"))
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Errorf("took %v; an all-cached request must not wait on the vision budget", elapsed)
	}
	if blocked.started.Load() != 0 {
		t.Error("no describer call should have been made")
	}
}
