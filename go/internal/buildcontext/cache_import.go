package buildcontext

import (
	"fmt"
	"io"
	"time"
)

// mappingImport reports how a build imported its cache mappings: the mode
// (the "index=" value of the log line), the count of maps in the public
// prefix, the count of entries in an imported delta, and the seconds of
// each step.
type mappingImport struct {
	mode            string
	prefix, entries int
	setupSeconds    float64
	// publicSeconds and sealSeconds are the import and the publication of
	// the public prefix; tailSeconds and tailSealSeconds those of the rest.
	publicSeconds, sealSeconds, tailSeconds, tailSealSeconds float64
}

// log writes the one line of a mapping import.
func (m mappingImport) log(stderr io.Writer, maps int) {
	cacheIndexLog(stderr, "Lake mapping import index=%s prefix_maps=%d tail_maps=%d delta_entries=%d setup_s=%.3f prefix_s=%.3f seal_s=%.3f tail_s=%.3f tail_seal_s=%.3f",
		m.mode, m.prefix, maps-m.prefix, m.entries, m.setupSeconds, m.publicSeconds, m.sealSeconds, m.tailSeconds, m.tailSealSeconds)
}

// importMappings gives the build's Lake its view of the cache mappings and
// imports what the view lacks. It is the whole mapping import of a build
// with a cache, between the frozen inputs and `lake build`.
//
// It chooses one of three starts, in this order:
//
//   - A workspace with a usable record of the maps that its last build
//     imported (recorded, cache_template.go) gets an empty private view and
//     only the entries that are new since then (index=template-delta).
//   - A store on Btrfs gets a view from the index generations
//     (cache_index.go, cache_tail.go): a hit, a tail hit, a tail delta, or a
//     miss that imports the maps and publishes a generation.
//   - Otherwise the build imports every map (index=fallback), into a
//     private view when the profile isolates its mappings.
//
// maps are the frozen, verified copies of the profile's maps, config the
// frozen Lake configuration and dir the build's private input directory.
// useView is called at most once, before the first Lake command, with the
// directory that Lake must read as its cache directory. run runs one Lake
// command. recorded stays: only a successful full build replaces it.
//
// cleanup is never nil. The caller runs it after the build, also when
// importMappings fails.
func importMappings(c Description, cache *CacheProfile, config string, maps []string, dir, recorded string, sandboxed bool,
	useView func(view string), run func(arguments []string) error, stderr io.Writer) (m mappingImport, cleanup func(), err error) {
	cleanup = func() {}
	setup := time.Now()
	known := prepareWorkspaceMapDelta(recorded, c, cache, maps, dir)
	if known.reason != "" {
		cacheIndexLog(stderr, "workspace map record not used: %s", known.reason)
	}
	// A workspace with a usable record gets an empty private view and
	// only the delta. The index generations hold complete imports, so
	// such a build neither reads nor publishes them.
	var index *publicMappingIndex
	if !known.ok {
		index, err = preparePublicMappingIndex(c, cache, config, maps, dir)
		if err != nil {
			cacheIndexLog(stderr, "public mapping index unavailable: %v", err)
		}
	}
	if index != nil && index.tail.reason != "" {
		cacheIndexLog(stderr, "private mapping index not reused: %s", index.tail.reason)
	}
	if index != nil {
		cleanup = func() {
			if err := removeMappingIndexTree(index.view); err != nil {
				cacheIndexLog(stderr, "remove public mapping index build view: %v", err)
			}
		}
		useView(index.view)
	} else if cache.IsolateMappings {
		view, err := privateCacheView(dir, cache.Directory, sandboxed)
		if err != nil {
			return m, cleanup, err
		}
		useView(view)
	}
	m.setupSeconds = time.Since(setup).Seconds()
	importMaps := func(start, end int) error {
		for i := start; i < end; i++ {
			if err := run(cache.Mappings[i].addArguments(maps[i], cache)); err != nil {
				return fmt.Errorf("import Lake cache mapping: %w", err)
			}
		}
		return nil
	}
	m.mode, m.prefix, m.entries = "fallback", 0, index.tailEntries()
	if known.ok {
		m.mode, m.prefix, m.entries = templateDelta, known.prefix, known.entries
	}
	if index != nil {
		m.prefix = index.prefix
		switch {
		case index.tail.mode != "":
			m.mode = index.tail.mode
		case index.hit:
			m.mode = "hit"
		default:
			m.mode = "miss"
			// An empty prefix has no public generation.
			if m.prefix > 0 {
				started := time.Now()
				if err := importMaps(0, m.prefix); err != nil {
					return m, cleanup, err
				}
				m.publicSeconds = time.Since(started).Seconds()
				started = time.Now()
				if cache.sharesWrites() {
					if err := index.publish(); err != nil {
						cacheIndexLog(stderr, "publish public mapping index: %v", err)
					}
				}
				m.sealSeconds = time.Since(started).Seconds()
			}
		}
	}
	tail := time.Now()
	switch m.mode {
	case tailHit:
	case tailDelta:
		if index.tail.entries > 0 {
			// Validate puts only root-package maps of the profile route in the tail.
			if err := run(CacheMapping{}.addArguments(index.tail.delta, cache)); err != nil {
				return m, cleanup, fmt.Errorf("import Lake cache mapping delta: %w", err)
			}
		}
	case templateDelta:
		if known.entries > 0 {
			// The delta holds only root-package entries of the profile route.
			if err := run(CacheMapping{}.addArguments(known.delta, cache)); err != nil {
				return m, cleanup, fmt.Errorf("import Lake cache mapping delta: %w", err)
			}
		}
	default:
		if err := importMaps(m.prefix, len(maps)); err != nil {
			return m, cleanup, err
		}
	}
	m.tailSeconds = time.Since(tail).Seconds()
	// The generation is sealed before lake build writes outputs into the view.
	// The imports already ran Lake on the build's sources, so only a publishing
	// build seals one.
	if index != nil && m.mode != tailHit && cache.sharesWrites() {
		started := time.Now()
		if err := index.publishPrivate(); err != nil {
			cacheIndexLog(stderr, "publish private mapping index: %v", err)
		}
		m.tailSealSeconds = time.Since(started).Seconds()
	}
	return m, cleanup, nil
}
