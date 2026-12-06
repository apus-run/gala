package layercache

import "context"

// PruningStore physically reclaims expired entries owned by the backend.
// It must recheck expiry when deleting so a renewed entry survives. Cleanup
// is confined to cache data, including when the database is shared with locks.
type PruningStore interface {
	Prune(ctx context.Context) error
}

// Prune runs the available physical expiry cleaners and reports whether one
// ran. Redis handles expiry itself; a Redis-only cache has no manual work.
func (c *Cache) Prune(ctx context.Context) (bool, error) {
	done, err := c.begin(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	ctx, cancel := c.operationContext(ctx)
	defer cancel()
	ran := false
	if local, ok := c.local.(interface{ DeleteExpired() }); ok {
		local.DeleteExpired()
		ran = true
	}
	if store, ok := c.remote.(PruningStore); ok {
		if err := store.Prune(ctx); err != nil {
			return true, &OpError{"prune", c.prefix, err}
		}
		ran = true
	}
	return ran, c.contextError(ctx)
}
