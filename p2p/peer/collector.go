package peer

import "time"

// CollectEvery is how often a node deletes the blocks no pin keeps, when nothing says
// otherwise.
const CollectEvery = 10 * time.Minute

// mockCollectEvery is how often a mock node collects: often, so a test that forgot a
// pin finds out.
const mockCollectEvery = time.Second

// collects runs the node's collector every so often until the node closes. A node
// that never made its DAG has no blocks, and makes none to collect them.
func (p *node) collects(every time.Duration) {
	p.collecting.Add(1)
	go func() {
		defer p.collecting.Done()
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-p.ctx.Done():
				return
			case <-t.C:
			}
			if !p.dag.made.Load() {
				continue
			}
			out, err := p.Collect(p.ctx)
			switch {
			case err != nil && p.ctx.Err() == nil:
				logger.Warnf("collecting blocks no pin keeps: %v", err)
			case out.Deleted > 0:
				logger.Debugf("collected %d blocks no pin keeps, kept %d", out.Deleted, out.Kept)
			}
		}
	}()
}
