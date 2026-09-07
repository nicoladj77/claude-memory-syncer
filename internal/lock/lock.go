// Package lock implements a simple cross-platform lock file with stale detection.
package lock

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// ErrBusy is returned when another process holds the lock.
var ErrBusy = errors.New("another memsync process holds the lock")

// Acquire creates the lock file exclusively. A lock older than stale is
// considered abandoned and is replaced. The returned function releases it.
func Acquire(path string, stale time.Duration) (func(), error) {
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintf(f, "%d %d\n", os.Getpid(), time.Now().Unix())
			f.Close()
			return func() { _ = os.Remove(path) }, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil, ErrBusy
		}
		fields := strings.Fields(string(b))
		if len(fields) == 2 {
			if ts, perr := strconv.ParseInt(fields[1], 10, 64); perr == nil {
				if time.Since(time.Unix(ts, 0)) < stale {
					return nil, ErrBusy
				}
			}
		}
		_ = os.Remove(path)
	}
	return nil, ErrBusy
}
