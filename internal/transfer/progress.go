package transfer

import "sync"

// treeProgress serializes per-file byte deltas across workers. Only the
// coordinator starts and finishes the aggregate progress display.
type treeProgress struct {
	mu     sync.Mutex
	parent interface{ Advanced(int64) }
}

func (p *treeProgress) Started(int64) {}

func (p *treeProgress) Advanced(delta int64) {
	if p.parent != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.parent.Advanced(delta)
	}
}

func (p *treeProgress) Finished() {}
