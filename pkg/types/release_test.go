package types

import "testing"

func TestOwnedBy_IsRelease(t *testing.T) {
	cases := []struct {
		name  string
		owner *OwnedBy
		want  bool
	}{
		{"nil is unmanaged", nil, false},
		{"same release and namespace", &OwnedBy{Release: "app", Namespace: "team-a"}, true},
		{"same name, other namespace", &OwnedBy{Release: "app", Namespace: "team-b"}, false},
		{"other release", &OwnedBy{Release: "other", Namespace: "team-a"}, false},
		// Stamps written before the namespace was recorded match by name.
		{"legacy stamp, same name", &OwnedBy{Release: "app"}, true},
		{"legacy stamp, other name", &OwnedBy{Release: "other"}, false},
	}
	for _, tc := range cases {
		if got := tc.owner.IsRelease("app", "team-a"); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
