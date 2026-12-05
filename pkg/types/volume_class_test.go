package types

import (
	"errors"
	"testing"
)

func TestCheckStorageClassChange(t *testing.T) {
	cases := []struct {
		name    string
		stored  Volume
		class   string
		refused bool
	}{
		{"same class while available", Volume{StorageClassName: "a", Handle: "h", Status: VolumeStatusAvailable}, "a", false},
		{"class left out", Volume{StorageClassName: "a", Handle: "h", Status: VolumeStatusAvailable}, "", false},
		{"pending, nothing made yet", Volume{StorageClassName: "a", Status: VolumeStatusPending}, "b", false},
		{"failed before any storage", Volume{StorageClassName: "typo", Status: VolumeStatusFailed}, "b", false},
		{"provisioning", Volume{StorageClassName: "a", Status: VolumeStatusProvisioning}, "b", true},
		{"available with storage", Volume{StorageClassName: "a", Handle: "h", Status: VolumeStatusAvailable}, "b", true},
		{"failed with storage", Volume{StorageClassName: "a", Handle: "h", Status: VolumeStatusFailed}, "b", true},
	}
	for _, tc := range cases {
		err := CheckStorageClassChange(&tc.stored, &Volume{StorageClassName: tc.class})
		if got := err != nil; got != tc.refused {
			t.Errorf("%s: refused=%v, want %v (%v)", tc.name, got, tc.refused, err)
		}
		if err != nil && !errors.Is(err, ErrStorageClassImmutable) {
			t.Errorf("%s: error does not match ErrStorageClassImmutable", tc.name)
		}
	}
}
