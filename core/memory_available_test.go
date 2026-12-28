package core

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

type fakeMemoryHost struct {
	t                         *testing.T
	meminfo, root, procCgroup string
	own, parent               string
}

// newFakeMemoryHost lays out /proc/meminfo, /proc/self/cgroup and a cgroup v2
// tree for a container process in system.slice/docker-1.scope on a host with
// 60 GiB available.
func newFakeMemoryHost(t *testing.T) *fakeMemoryHost {
	dir := t.TempDir()
	h := &fakeMemoryHost{
		t:          t,
		meminfo:    filepath.Join(dir, "meminfo"),
		root:       filepath.Join(dir, "cgroup"),
		procCgroup: filepath.Join(dir, "self-cgroup"),
	}
	h.parent = filepath.Join(h.root, "system.slice")
	h.own = filepath.Join(h.parent, "docker-1.scope")
	require.NoError(t, os.MkdirAll(h.own, 0o755))
	h.write(h.meminfo, "MemTotal:       65536000 kB\nMemFree:         1000000 kB\nMemAvailable:   62914560 kB\n")
	h.write(h.procCgroup, "0::/system.slice/docker-1.scope\n")
	return h
}

func (h *fakeMemoryHost) write(path, content string) {
	require.NoError(h.t, os.WriteFile(path, []byte(content), 0o644))
}

func (h *fakeMemoryHost) cgroup(dir, max, current, stat string) {
	h.write(filepath.Join(dir, "memory.max"), max+"\n")
	h.write(filepath.Join(dir, "memory.current"), current+"\n")
	h.write(filepath.Join(dir, "memory.stat"), stat)
}

func (h *fakeMemoryHost) available() uint64 {
	return memoryAvailable(h.meminfo, h.root, h.procCgroup)
}

const testGiB = 1 << 30

// An orchestrator in a container limited to 4 GiB on a host with 60 GiB free
// must see the container's headroom: against host memory its admission check
// never refuses work, and the container's kernel kills it instead.
func TestMemoryAvailableHonorsTheContainerMemoryLimit(t *testing.T) {
	h := newFakeMemoryHost(t)
	// 4 GiB limit, 3.75 GiB charged of which 0.25 GiB is reclaimable file cache.
	h.cgroup(h.own, "4294967296", "4026531840", "anon 3758096384\nfile 268435456\ninactive_file 268435456\nactive_file 0\n")
	require.Equal(t, uint64(testGiB/2), h.available())
}

// Page cache on the active LRU list is reclaimed before the kernel kills a
// process at the cgroup's limit, just like inactive cache, so a container whose
// charge is mostly recently read files still has that memory available.
// Swap-backed memory such as tmpfs stays charged.
func TestMemoryAvailableCountsActivePageCacheAsAvailable(t *testing.T) {
	h := newFakeMemoryHost(t)
	// 4 GiB limit, 3.9 GiB charged: 0.5 GiB anon, 0.4 GiB tmpfs and 3 GiB of
	// file cache of which 2.75 GiB is active.
	h.cgroup(h.own, "4294967296", "4187593113",
		"anon 536870912\nfile 3650722201\nshmem 429496729\nactive_anon 0\ninactive_anon 966367641\nactive_file 2952790016\ninactive_file 268435456\n")
	// Charged and not reclaimable: 4187593113 - 2952790016 - 268435456.
	require.Equal(t, uint64(4294967296-966367641), h.available())
}

// A cgroup whose whole charge is reclaimable file cache has its whole limit
// available.
func TestMemoryAvailableCountsAChargeOfOnlyFileCacheAsAvailable(t *testing.T) {
	h := newFakeMemoryHost(t)
	h.cgroup(h.own, "1073741824", "1073741824", "anon 0\nfile 1073741824\nactive_file 0\ninactive_file 1073741824\n")
	require.Equal(t, uint64(testGiB), h.available())
}

// A limit on an enclosing cgroup is shared with its other children and applies
// when it leaves less than the process's own.
func TestMemoryAvailableHonorsAnEnclosingLimit(t *testing.T) {
	h := newFakeMemoryHost(t)
	h.cgroup(h.own, "max", "1073741824", "inactive_file 0\n")
	h.cgroup(h.parent, "8589934592", "8053063680", "inactive_file 0\n")
	require.Equal(t, uint64(testGiB/2), h.available())
}

// Memory charged beyond the limit leaves no headroom rather than wrapping.
func TestMemoryAvailableIsZeroAtTheLimit(t *testing.T) {
	h := newFakeMemoryHost(t)
	h.cgroup(h.own, "4294967296", "4300000000", "inactive_file 0\n")
	require.Equal(t, uint64(0), h.available())
}

// Without a cgroup limit the host's available memory decides, and without
// either nothing is known.
func TestMemoryAvailableFallsBackToHostMemory(t *testing.T) {
	h := newFakeMemoryHost(t)
	h.cgroup(h.own, "max", "1073741824", "inactive_file 0\n")
	require.Equal(t, uint64(62914560*1024), h.available())

	missing := filepath.Join(h.root, "missing")
	require.Equal(t, uint64(math.MaxUint64), memoryAvailable(missing, missing, missing))
}
