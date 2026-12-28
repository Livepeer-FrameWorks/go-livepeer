package core

import (
	"bufio"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// memoryAvailable returns the bytes of memory this process can still use: the
// host's MemAvailable from meminfo, or less when a cgroup v2 memory limit on
// the process's cgroup path leaves less. A container's memory limit and not the
// host's free memory decides when its kernel kills the process, so an
// admission check against host memory alone admits work the container cannot
// hold. It returns math.MaxUint64 when neither is known.
func memoryAvailable(meminfo, cgroupRoot, procCgroup string) uint64 {
	avail := hostMemAvailable(meminfo)
	if cg, ok := cgroupMemoryAvailable(cgroupRoot, procCgroup); ok && cg < avail {
		avail = cg
	}
	return avail
}

// hostMemAvailable reads MemAvailable from a meminfo file (kernel 3.14+).
func hostMemAvailable(meminfo string) uint64 {
	f, err := os.Open(meminfo)
	if err != nil {
		return math.MaxUint64
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 2 && fields[0] == "MemAvailable:" {
			if kb, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				return kb * 1024
			}
		}
	}
	return math.MaxUint64
}

// cgroupMemoryAvailable returns the smallest headroom of every cgroup v2 from
// this process's own up to the root that sets memory.max: the limit less the
// memory charged to that cgroup which the kernel cannot reclaim without
// swapping. That is memory.current less the page cache on both file LRU lists
// (active_file and inactive_file in memory.stat): at the limit the kernel
// reclaims file cache from either list before it kills a process, and the
// kernel's own MemAvailable, which hostMemAvailable reads, counts both lists
// as available too. Swap-backed memory such as tmpfs and shared memory sits on
// the anon lists and stays charged. ok is false when no cgroup on the path sets
// a limit.
func cgroupMemoryAvailable(root, procCgroup string) (avail uint64, ok bool) {
	data, err := os.ReadFile(procCgroup)
	if err != nil {
		return 0, false
	}
	rel, found := "", false
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "0::") {
			rel, found = strings.TrimPrefix(line, "0::"), true
			break
		}
	}
	if !found {
		return 0, false
	}
	root = filepath.Clean(root)
	dir := filepath.Join(root, filepath.Clean("/"+rel))
	avail = math.MaxUint64
	for {
		if limit, hasLimit := readCgroupMemoryValue(filepath.Join(dir, "memory.max")); hasLimit {
			if current, hasCurrent := readCgroupMemoryValue(filepath.Join(dir, "memory.current")); hasCurrent {
				used := current - min(current, readCgroupFileCache(dir))
				headroom := uint64(0)
				if limit > used {
					headroom = limit - used
				}
				if headroom < avail {
					avail = headroom
				}
				ok = true
			}
		}
		if dir == root || !strings.HasPrefix(dir, root+"/") {
			break
		}
		dir = filepath.Dir(dir)
	}
	return avail, ok
}

// readCgroupMemoryValue reads a single byte count such as memory.max or
// memory.current; "max" means no limit and reads as not set.
func readCgroupMemoryValue(path string) (uint64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	return v, err == nil
}

// readCgroupFileCache returns the page cache on a cgroup's active and inactive
// file LRU lists.
func readCgroupFileCache(dir string) uint64 {
	data, err := os.ReadFile(filepath.Join(dir, "memory.stat"))
	if err != nil {
		return 0
	}
	var cache uint64
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && (fields[0] == "active_file" || fields[0] == "inactive_file") {
			v, _ := strconv.ParseUint(fields[1], 10, 64)
			cache += v
		}
	}
	return cache
}
