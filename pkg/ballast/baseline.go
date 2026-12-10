package ballast

import "math"

// HPARecommend is the Kubernetes HPA formula: desired = ceil(ready * util / target),
// with the default 10% tolerance band in which nothing changes.
func HPARecommend(current, ready int, util, target float64) int {
	if target <= 0 {
		target = 0.6
	}
	if ready <= 0 {
		return maxInt(current, 1)
	}
	ratio := util / target
	if math.Abs(ratio-1) <= 0.1 {
		return current
	}
	return maxInt(int(math.Ceil(float64(ready)*ratio)), 1)
}

// FastLoop is the classic controller that runs every sub-step inside the [min,max]
// band the slow (LLM) loop last applied. Scale-up is immediate; scale-down uses the
// HPA stabilization window: the highest recommendation over the window wins.
type FastLoop struct {
	Window int              `json:"window"` // sub-steps
	Recs   map[string][]int `json:"recs"`
}

func NewFastLoop(window int) *FastLoop {
	return &FastLoop{Window: window, Recs: map[string][]int{}}
}

// Step returns the new desired replica count for one service.
func (f *FastLoop) Step(svc string, desired, ready int, util, target float64, min, max int) int {
	rec := HPARecommend(desired, ready, util, target)
	h := append(f.Recs[svc], rec)
	if len(h) > f.Window {
		h = h[len(h)-f.Window:]
	}
	f.Recs[svc] = h
	next := rec
	if rec < desired {
		// Scale down only to the highest recommendation in the window.
		hi := rec
		for _, r := range h {
			if r > hi {
				hi = r
			}
		}
		next = minInt(desired, hi)
	}
	return clampInt(next, min, max)
}

// Reset forgets history for a service (e.g. after the slow loop moves desired).
func (f *FastLoop) Reset(svc string) { delete(f.Recs, svc) }
