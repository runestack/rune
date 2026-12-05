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
		{"provision retry scheduled", Volume{StorageClassName: "a", Status: VolumeStatusFailed,
			StatusReason: VolumeReasonProvisionFailedWillRetry}, "b", true},
		{"stalled, retries exhausted", Volume{StorageClassName: "a", Status: VolumeStatusStalled}, "b", false},
		{"class-less legacy volume set to the default", Volume{Handle: "h", Status: VolumeStatusAvailable}, "std", false},
		{"class-less legacy volume set to another class", Volume{Handle: "h", Status: VolumeStatusAvailable}, "b", true},
	}
	for _, tc := range cases {
		err := CheckStorageClassChange(&tc.stored, &Volume{StorageClassName: tc.class}, "std")
		if got := err != nil; got != tc.refused {
			t.Errorf("%s: refused=%v, want %v (%v)", tc.name, got, tc.refused, err)
		}
		if err != nil && !errors.Is(err, ErrStorageClassImmutable) {
			t.Errorf("%s: error does not match ErrStorageClassImmutable", tc.name)
		}
	}
}
