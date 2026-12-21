// Package names builds and recognizes the names tasuki gives its VMs.
//
// A VM name is "<prefix>-<pool slug>-<6 hex digits>", for example
// "tasuki-macos-26-xcode-26-6-a1b2c3". The runner registered on GitHub gets
// the same name, so the two can be matched up. Only names of exactly this
// shape are ever stopped or deleted by tasuki.
package names

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	"github.com/bettalab-me/tasuki/internal/config"
)

// maxLen keeps names within GitHub's runner name limit (64).
const maxLen = 63

// VMName returns a new random VM (and runner) name for a pool.
func VMName(prefix, pool string) string {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand does not fail on macOS
	}
	slug := config.Slug(pool)
	if room := maxLen - len(prefix) - 1 - 1 - 6; len(slug) > room {
		slug = slug[:room]
		for len(slug) > 0 && slug[len(slug)-1] == '-' {
			slug = slug[:len(slug)-1]
		}
	}
	return fmt.Sprintf("%s-%s-%s", prefix, slug, hex.EncodeToString(b[:]))
}

// IsManaged reports whether name has the exact shape of a tasuki VM name for
// the given prefix.
func IsManaged(prefix, name string) bool {
	re := regexp.MustCompile(`^` + regexp.QuoteMeta(prefix) + `-[a-z0-9]+(-[a-z0-9]+)*-[0-9a-f]{6}$`)
	return len(name) <= maxLen && re.MatchString(name)
}

// Images built from recipes are named "<prefix>-recipe.<recipe slug>.<hash>",
// for example "tasuki-recipe.app-foo.1a2b3c4d5e6f". While an image is built
// and checked, the VMs involved carry the suffixes ".build" and ".verify".
// The dots keep these names apart from runner VM names, which never contain
// one.
const (
	BuildSuffix  = ".build"
	VerifySuffix = ".verify"
)

// RecipeImagePrefix is the start of every image name of the recipe.
func RecipeImagePrefix(prefix, recipe string) string {
	return prefix + "-recipe." + config.Slug(recipe) + "."
}

// RecipeImage returns the name of the image built from a recipe whose
// inputs hash to hash.
func RecipeImage(prefix, recipe, hash string) string {
	return RecipeImagePrefix(prefix, recipe) + hash
}

// IsRecipeImage reports whether name is an image built from a recipe, or a
// VM left over from building or checking one.
func IsRecipeImage(prefix, name string) bool {
	return strings.HasPrefix(name, prefix+"-recipe.")
}

// SlotMAC returns the fixed MAC address for a host slot. It is locally
// administered and unicast, so it never collides with real hardware. Reusing
// one address per slot keeps DHCP leases from piling up in Tart's /24.
func SlotMAC(slot int) string {
	return fmt.Sprintf("02:68:61:69:73:%02x", slot+1)
}
