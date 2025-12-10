package ttlmap

import (
	"errors"
)

// ErrTypeMismatch is returned when the cached value cannot be cast to the requested generic type.
var ErrTypeMismatch = errors.New("ttlmap: cached value has different type")

// Fetch returns a strictly typed value from the cache, fetching from the provided source function when missing.
//
// If waitFresh is true and the item exists but is expired, Fetch will block until a fresh
// value is obtained (singleflight per key). It will never return a stale or empty value in this mode.
// If waitFresh is false and the item exists but is expired, Fetch will return the stale value
// immediately and trigger a background refresh (stale-while-revalidate), avoiding contention.
func Fetch[T any](m CacheMap, key string, source func(string) (T, error), waitFresh bool) (T, error) {
	var zero T
	var returnValue T

retry:
	shard := m.GetShard(key)
	shard.RLock()
	itm, ok := shard.items[key]
	if ok {
		// Found an item – type check first
		castVal, okCast := itm.GetValue().(T)
		shard.RUnlock()
		if !okCast {
			return zero, ErrTypeMismatch
		}

		// If not expired, return immediately
		if !itm.Expired() {
			return castVal, nil
		}

		// Expired
		if waitFresh {
			// Singleflight: one refresher per key; others wait
			if backgroundMutex.Lock(key) {
				// We are the refresher
				defer backgroundMutex.Unlock(key)
				// Re-check cache in case another writer refreshed while we raced to lock
				if v, ok2 := m.TouchGet(key, false); ok2 {
					if cast, okc := v.(T); okc {
						// Ensure freshness
						// If still expired, fall-through to refresh
						if it2, okItem := m.GetItem(key); okItem && !it2.Expired() {
							return cast, nil
						}
					} else {
						return zero, ErrTypeMismatch
					}
				}
				// Call source without holding shard locks
				val, err := source(key)
				if err != nil {
					return zero, err
				}
				m.Set(key, val, nil)
				return val, nil
			}
			// Someone else is updating; wait, then retry to ensure freshness
			backgroundMutex.Wait(key)
			goto retry
		}

		// Not waiting for fresh: return stale and trigger background refresh
		returnValue = castVal
		go m.BackgroundUpdate(key, func() (interface{}, error) {
			val, err := source(key)
			if err != nil {
				return nil, err
			}
			return val, nil
		})
		return returnValue, nil
	}
	shard.RUnlock()

	// Miss: ensure singleflight and never hold shard locks during source
	if backgroundMutex.Lock(key) {
		// We will populate
		defer backgroundMutex.Unlock(key)
		// Double-check in case another goroutine set it before we got here
		if v, ok2 := m.TouchGet(key, false); ok2 {
			if cast, okc := v.(T); okc {
				return cast, nil
			}
			return zero, ErrTypeMismatch
		}
		value, err := source(key)
		if err != nil {
			return zero, err
		}
		m.Set(key, value, nil)
		return value, nil
	}
	// Another goroutine is populating; wait and retry
	backgroundMutex.Wait(key)
	goto retry
}
