package cache

import "strings"

// Store keys are "<namespace>/<...>/<hash>". Each protocol owns a namespace so
// its entries can never collide with another's, whatever the protocols call
// their own routes or object kinds. These names are the storage layout: do not
// derive them from a protocol's terminology.
const (
	NamespaceNx    = "nx"
	NamespaceBazel = "bazel"
)

// BazelKind is a kind of Bazel cache entry, named independently of the URL
// path segments the Bazel protocol uses for it.
type BazelKind string

const (
	BazelAction BazelKind = "action"
	BazelBlob   BazelKind = "blob"
)

func NxKey(hash string) string { return NamespaceNx + "/" + hash }

func BazelKey(kind BazelKind, hash string) string {
	return NamespaceBazel + "/" + string(kind) + "/" + hash
}

// Immutable reports whether the content under key never changes once written,
// which makes it safe to keep in a local tier. Bazel action results are
// replaced in place and must always be read from the backing store.
func Immutable(key string) bool {
	return !strings.HasPrefix(key, NamespaceBazel+"/"+string(BazelAction)+"/")
}
