package shim

import (
	"context"
	"strings"
	"sync"

	"github.com/guyue625/visionshim/internal/adapter"
	"github.com/guyue625/visionshim/internal/cache"
	"github.com/guyue625/visionshim/internal/vision"
)

// job is one vision call, plus every ref index that wants its result.
type job struct {
	key     string
	image   vision.Image
	indexes []int
}

// describeAll returns one description per ref, in the same order as refs.
//
// Three rules from the design doc are enforced here:
//   - cache hits do not consume the max_images budget
//   - when the uncached set exceeds the budget, the LAST N survive
//   - one deadline covers the whole phase, shared by every concurrent call
func (s *Shim) describeAll(ctx context.Context, refs []adapter.MediaRef) []string {
	out := make([]string, len(refs))
	jobs, order := s.planJobs(refs, out)

	var todo []*job
	for _, key := range order {
		j := jobs[key]
		if description, hit := s.opts.Cache.Get(key); hit {
			for _, index := range j.indexes {
				out[index] = description
			}
			continue
		}
		todo = append(todo, j)
	}

	// Apply the cap to the UNCACHED set only, keeping the last N. Later in
	// document order means closer to what the user is asking about now.
	if len(todo) > s.opts.MaxImages {
		skipped := todo[:len(todo)-s.opts.MaxImages]
		placeholder := skippedPlaceholder(s.opts.MaxImages)
		for _, j := range skipped {
			for _, index := range j.indexes {
				out[index] = placeholder
			}
		}
		s.opts.Logger.Info("skipped images over the per-request limit",
			"skipped", len(skipped), "limit", s.opts.MaxImages)
		todo = todo[len(todo)-s.opts.MaxImages:]
	}

	if len(todo) == 0 {
		// Everything was cached or skipped. Do not create a deadline we would
		// then have nothing to spend it on.
		return out
	}

	s.runJobs(ctx, todo, out)
	return out
}

// runJobs executes the vision calls under one shared deadline and a concurrency
// cap, writing each result (or placeholder) into out.
func (s *Shim) runJobs(ctx context.Context, todo []*job, out []string) {
	// ONE deadline for the whole phase. Per-call timeouts would stack across
	// batches and make us the reason the client times out.
	phaseCtx, cancel := context.WithTimeout(ctx, s.opts.Timeout)
	defer cancel()

	slots := make(chan struct{}, s.opts.Concurrency)
	var wg sync.WaitGroup

	for _, j := range todo {
		wg.Add(1)
		go func(j *job) {
			defer wg.Done()

			// Acquiring a slot is itself cancellable, so queued jobs stop
			// waiting the moment the budget is gone.
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-phaseCtx.Done():
				fill(out, j.indexes, failurePlaceholder(phaseCtx.Err()))
				return
			}

			description, err := s.opts.Describer.Describe(phaseCtx, j.image)
			switch {
			case err != nil:
				s.opts.Logger.Warn("describe image failed, using placeholder", "error", err)
				fill(out, j.indexes, failurePlaceholder(err))
			case strings.TrimSpace(description) == "":
				s.opts.Logger.Warn("vision model returned an empty description, using placeholder")
				fill(out, j.indexes, failurePlaceholder(errEmptyDescription))
			default:
				// Only successes are cached. A transient blip must not make this
				// image permanently broken in every later turn.
				s.opts.Cache.Put(j.key, description)
				fill(out, j.indexes, description)
			}
		}(j)
	}

	wg.Wait()
}

// fill writes value at every index. Each job owns a disjoint set of indexes, so
// concurrent writes into out never overlap.
func fill(out []string, indexes []int, value string) {
	for _, index := range indexes {
		out[index] = value
	}
}

// planJobs groups refs into one job per distinct cache key, preserving document
// order, and fills out[i] for refs that need no vision call at all.
func (s *Shim) planJobs(refs []adapter.MediaRef, out []string) (map[string]*job, []string) {
	jobs := make(map[string]*job)
	var order []string

	for i, ref := range refs {
		if ref.DecodeErr != nil {
			// Located but unusable. It still must be replaced, or the broken
			// part reaches the text-only model and the request is rejected.
			out[i] = failurePlaceholder(ref.DecodeErr)
			continue
		}

		key := cache.Key(cache.HashContent(ref.Data, ref.URL), s.opts.Model, s.opts.Prompt)
		if existing, seen := jobs[key]; seen {
			// Same image again, typically the same picture repeated through the
			// conversation history. One call serves all of them.
			existing.indexes = append(existing.indexes, i)
			continue
		}
		jobs[key] = &job{key: key, image: toImage(ref), indexes: []int{i}}
		order = append(order, key)
	}

	return jobs, order
}

// toImage converts a located ref into the vision package's own type. This
// conversion is why adapter and vision never need to know about each other.
func toImage(ref adapter.MediaRef) vision.Image {
	return vision.Image{MIMEType: ref.MIMEType, Data: ref.Data, URL: ref.URL}
}
