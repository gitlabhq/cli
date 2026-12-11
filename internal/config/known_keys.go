package config

import (
	"fmt"
	"strings"
	"sync"
)

var knownKeys = sync.OnceValue(func() map[string]struct{} {
	out := map[string]struct{}{}
	for i := range KeySchema {
		if KeySchema[i].UserSettable {
			out[KeySchema[i].Name] = struct{}{}
		}
	}
	return out
})

func KnownKeys() map[string]struct{} {
	return knownKeys()
}

func IsKnownKey(key string) bool {
	_, ok := KnownKeys()[ConfigKeyEquivalence(key)]
	return ok
}

// renamedKeys maps a key glab no longer reads to the key that replaced it.
var renamedKeys = map[string]string{
	"artifact_registry_domains": "artifact_central_domains",
}

// RenamedKeyError returns an error naming the replacement when key was
// renamed, and nil otherwise.
func RenamedKeyError(key string) error {
	if replacement, ok := renamedKeys[strings.ToLower(key)]; ok {
		return fmt.Errorf("%q was renamed to %q", key, replacement)
	}
	return nil
}
