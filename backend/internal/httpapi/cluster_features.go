package httpapi

import (
	"context"
	"log"
	"slices"
	"sync"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
)

// clusterFeatures remembers what the cluster last said it can do, for when it does not answer.
type clusterFeatures struct {
	mu    sync.Mutex
	known map[string]bool
}

// read asks for all features at once. One that the cluster does not tell of is as it was last known. One that was never
// known is true and in unread: false would say that the cluster lacks it.
func (f *clusterFeatures) read(ctx context.Context, asks map[string]func(context.Context) (bool, error)) (has map[string]bool, unread []string) {
	has, unread = make(map[string]bool, len(asks)), []string{}
	var wg crash.Group
	for name, ask := range asks {
		wg.Go(func() {
			ok, err := ask(ctx)
			f.mu.Lock()
			defer f.mu.Unlock()
			if err == nil {
				f.known[name] = ok
			} else {
				log.Printf("look up %s: %v", name, err)
				known := false
				if ok, known = f.known[name]; !known {
					ok, unread = true, append(unread, name)
				}
			}
			has[name] = ok
		})
	}
	wg.Wait()
	slices.Sort(unread)
	return has, unread
}
