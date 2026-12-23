package sequencer

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
)

// Markets runs one Sequencer per market. Each has its own goroutine, WAL, and
// snapshot under root/<market>, so markets never contend with each other.
type Markets struct {
	byName map[string]*Sequencer
}

// OpenMarkets opens (and recovers) every named market under root. base
// supplies the shared settings; its Market and Dir are set per market. If any
// market fails to open, the ones already opened are closed.
func OpenMarkets(root string, names []string, base Config) (*Markets, error) {
	m := &Markets{byName: make(map[string]*Sequencer, len(names))}
	for _, name := range names {
		if _, dup := m.byName[name]; dup {
			m.Close()
			return nil, fmt.Errorf("sequencer: market %q listed twice", name)
		}
		cfg := base
		cfg.Market = name
		cfg.Dir = filepath.Join(root, name)
		s, err := Open(cfg)
		if err != nil {
			m.Close()
			return nil, err
		}
		m.byName[name] = s
	}
	return m, nil
}

// Get returns the market's Sequencer.
func (m *Markets) Get(market string) (*Sequencer, bool) {
	s, ok := m.byName[market]
	return s, ok
}

// Names returns the market names in sorted order.
func (m *Markets) Names() []string {
	names := make([]string, 0, len(m.byName))
	for name := range m.byName {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// SnapshotAll writes a snapshot of every market, so the next start replays
// little or no WAL. It returns the errors joined.
func (m *Markets) SnapshotAll() error {
	var errs []error
	for _, name := range m.Names() {
		if err := m.byName[name].Snapshot(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// Close closes every market and returns their errors joined.
func (m *Markets) Close() error {
	var errs []error
	for _, s := range m.byName { // order does not matter: markets are independent
		errs = append(errs, s.Close())
	}
	return errors.Join(errs...)
}
