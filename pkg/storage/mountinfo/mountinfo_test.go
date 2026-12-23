package mountinfo

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const table = `22 1 253:1 / / rw,relatime shared:1 - ext4 /dev/vda1 rw
40 22 8:16 / /var/lib/rune/mounts/data rw,relatime shared:20 - ext4 /dev/sdb rw
51 40 8:32 / /var/lib/rune/mounts/data rw,relatime shared:25 - ext4 /dev/sdc rw
60 22 8:48 / /var/lib/rune/mounts/prod/data rw,relatime shared:30 - ext4 /dev/sdd rw
61 22 8:64 / /mnt/with\040space rw - ext4 /dev/sde rw
`

func TestParseStack(t *testing.T) {
	cases := []struct {
		path string
		want []Dev
	}{
		{"/var/lib/rune/mounts/data", []Dev{{8, 16}, {8, 32}}},
		{"/var/lib/rune/mounts/data/", []Dev{{8, 16}, {8, 32}}},
		{"/var/lib/rune/mounts/prod/data", []Dev{{8, 48}}},
		{"/var/lib/rune/mounts/prod", nil},
		{"/mnt/with space", []Dev{{8, 64}}},
	}
	for _, c := range cases {
		got, err := parseStack(strings.NewReader(table), c.path, noBtrfs)
		require.NoError(t, err, c.path)
		assert.Equal(t, c.want, got, c.path)
	}
}

// The stack order comes from the parent links, not from line order.
func TestParseStack_OrderFromParents(t *testing.T) {
	reordered := `51 40 8:32 / /m rw - ext4 /dev/sdc rw
40 22 8:16 / /m rw - ext4 /dev/sdb rw
`
	got, err := parseStack(strings.NewReader(reordered), "/m", noBtrfs)
	require.NoError(t, err)
	assert.Equal(t, []Dev{{8, 16}, {8, 32}}, got)
}

func TestParseStack_Malformed(t *testing.T) {
	_, err := parseStack(strings.NewReader("garbage\n"), "/m", noBtrfs)
	assert.Error(t, err)
}

func TestParseMountPoints(t *testing.T) {
	got, err := parseMountPoints(strings.NewReader(table+"70 22 8:16 / /var/lib/rune/mounts/prod/data2 rw - ext4 /dev/sdb rw\n"), Dev{8, 16}, noBtrfs)
	require.NoError(t, err)
	assert.Equal(t, []string{"/var/lib/rune/mounts/data", "/var/lib/rune/mounts/prod/data2"}, got)

	got, err = parseMountPoints(strings.NewReader(table), Dev{9, 9}, noBtrfs)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func noBtrfs(string) (Dev, []Dev) { return Dev{}, nil }

// A btrfs mount shows an anonymous device number; it counts as the device it
// was mounted from, and as any other device of its file system.
func TestParseMountPoints_Btrfs(t *testing.T) {
	btrfs := "80 1 0:45 / /srv rw,relatime shared:9 - btrfs /dev/vdc rw,space_cache=v2\n" +
		"81 1 0:46 / /other rw - btrfs /dev/vdd rw\n" +
		"82 1 0:47 / /gone rw - btrfs /dev/disk/by-id/removed rw\n"
	devs := func(source string) (Dev, []Dev) {
		switch source {
		case "/dev/vdc":
			return Dev{252, 32}, []Dev{{252, 32}, {252, 48}}
		case "/dev/vdd":
			return Dev{252, 64}, []Dev{{252, 64}}
		}
		return Dev{}, nil
	}
	got, err := parseMountPoints(strings.NewReader(table+btrfs), Dev{252, 48}, devs)
	require.NoError(t, err)
	assert.Equal(t, []string{"/srv"}, got, "a second device of the file system")
	got, err = parseMountPoints(strings.NewReader(table+btrfs), Dev{8, 16}, devs)
	require.NoError(t, err)
	assert.Equal(t, []string{"/var/lib/rune/mounts/data"}, got)

	stack, err := parseStack(strings.NewReader(table+btrfs), "/srv", devs)
	require.NoError(t, err)
	assert.Equal(t, []Dev{{252, 32}}, stack, "the device it was mounted from, as MountedAt compares")
	stack, err = parseStack(strings.NewReader(table+btrfs), "/gone", devs)
	require.NoError(t, err)
	assert.Equal(t, []Dev{{0, 47}}, stack, "a source that is no device keeps the number shown")
}

func TestTopIs(t *testing.T) {
	own, other := Dev{8, 16}, Dev{8, 32}
	got, err := topIs(nil, own, "/m")
	require.NoError(t, err)
	assert.False(t, got)
	got, err = topIs([]Dev{other, own}, own, "/m")
	require.NoError(t, err)
	assert.True(t, got)
	_, err = topIs([]Dev{own, other}, own, "/m")
	assert.ErrorContains(t, err, "8:32 is mounted at /m")
}
