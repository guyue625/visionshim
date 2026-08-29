package shim

import (
	"context"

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

	for _, j := range todo {
		description, err := s.opts.Describer.Describe(ctx, j.image)
		if err != nil || description == "" {
			if err == nil {
				err = errEmptyDescription
			}
			s.opts.Logger.Warn("describe image failed, using placeholder", "error", err)
			placeholder := failurePlaceholder(err)
			for _, index := range j.indexes {
				out[index] = placeholder
			}
			continue
		}
		// Only successful descriptions are cached: a transient blip must not
		// make this image permanently broken in every later turn.
		s.opts.Cache.Put(j.key, description)
		for _, index := range j.indexes {
			out[index] = description
		}
	}

	return out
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
