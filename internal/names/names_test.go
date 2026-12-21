package names

import (
	"strings"
	"testing"
)

func TestVMName(t *testing.T) {
	n := VMName("tasuki", "macos-26-xcode-26.6")
	if !strings.HasPrefix(n, "tasuki-macos-26-xcode-26-6-") || len(n) != len("tasuki-macos-26-xcode-26-6-")+6 {
		t.Fatalf("unexpected name %q", n)
	}
	if !IsManaged("tasuki", n) {
		t.Fatalf("%q should be managed", n)
	}
	long := VMName("tasuki", strings.Repeat("abcdefghij-", 10))
	if len(long) > 63 || !IsManaged("tasuki", long) {
		t.Fatalf("long name %q (len %d)", long, len(long))
	}
}

func TestIsManaged(t *testing.T) {
	for name, want := range map[string]bool{
		"tasuki-macos-26-xcode-26-6-a1b2c3": true,
		"tasuki-x-000000":                   true,
		"xcode-26.6":                        false, // an image
		"tasuki-macos-26-xcode-26-6":        false, // no random part
		"tasuki-macos-a1b2c3d":              false, // 7 hex digits
		"tasuki-MACOS-a1b2c3":               false,
		"tasuki--a1b2c3":                    false,
		"other-macos-a1b2c3":                false,
		"tasuki-macos-26.6-a1b2c3":          false,
		"ghcr.io/cirruslabs/macos:latest":   false,
		"tasuki-e2e-xcode-26.6-9086eb45":    false, // the M0 test names
	} {
		if got := IsManaged("tasuki", name); got != want {
			t.Errorf("IsManaged(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestSlotMAC(t *testing.T) {
	if SlotMAC(0) == SlotMAC(1) || SlotMAC(0) != "02:68:61:69:73:01" {
		t.Fatalf("SlotMAC: %s %s", SlotMAC(0), SlotMAC(1))
	}
}

func TestRecipeImageNames(t *testing.T) {
	img := RecipeImage("tasuki", "App_Foo", "1a2b3c4d5e6f")
	if img != "tasuki-recipe.app-foo.1a2b3c4d5e6f" {
		t.Errorf("RecipeImage = %q", img)
	}
	for _, n := range []string{img, img + BuildSuffix, img + VerifySuffix} {
		if !IsRecipeImage("tasuki", n) {
			t.Errorf("IsRecipeImage(%q) = false", n)
		}
		if IsManaged("tasuki", n) {
			t.Errorf("IsManaged(%q) = true: cleanup would delete an image", n)
		}
	}
	// A runner VM of a pool named "recipe" is not an image.
	if IsRecipeImage("tasuki", VMName("tasuki", "recipe")) {
		t.Error("runner VM taken for a recipe image")
	}
	if IsRecipeImage("tasuki", "xcode-26.6") {
		t.Error("base image taken for a recipe image")
	}
}
