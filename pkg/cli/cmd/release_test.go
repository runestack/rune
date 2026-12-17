package cmd

import (
	"bytes"
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/stretchr/testify/require"
)

func TestPrintKeptVolumes(t *testing.T) {
	const list = "Kept these volumes and their data. Casting release app again uses them again:\n"
	retain := client.KeptVolume{Namespace: "default", Name: "a"}
	deletes := client.KeptVolume{Namespace: "default", Name: "b", ReclaimPolicy: "delete"}
	for name, tc := range map[string]struct {
		kept  client.KeptVolumes
		asked bool
		want  string
	}{
		"none": {client.KeptVolumes{}, true, ""},
		"retain": {client.KeptVolumes{Volumes: []client.KeptVolume{retain}}, true,
			list + "  - default/a (reclaimPolicy: retain)\n"},
		"delete": {client.KeptVolumes{Volumes: []client.KeptVolume{retain, deletes}}, true,
			list + "  - default/a (reclaimPolicy: retain)\n  - default/b (reclaimPolicy: delete)\n" +
				"Those with reclaimPolicy: delete lose their data when you delete them with 'rune volume delete', or when you cast the release again and then delete it without --keep-volumes.\n"},
		"asked earlier": {client.KeptVolumes{Volumes: []client.KeptVolume{retain}}, false,
			"An earlier delete of this release didn't finish, and was asked to keep the volumes, so this one kept them too.\n" + list + "  - default/a (reclaimPolicy: retain)\n"},
		"too late": {client.KeptVolumes{Warning: "may be gone: default/db"}, true, "⚠ may be gone: default/db\n"},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			printKeptVolumes(&out, "app", tc.kept, tc.asked)
			require.Equal(t, tc.want, out.String())
		})
	}
}
