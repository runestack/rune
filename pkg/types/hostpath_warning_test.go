package types

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCastFile_LintWarnings_HostPathFromASecret(t *testing.T) {
	cf, err := ParseCastFileFromBytes([]byte(`
volumes:
  - {name: hidden, storageClassName: local-host, size: 1Gi, parameters: {hostPath: "secret:paths.default.rune/data"}}
  - {name: short, storageClassName: local-host, size: 1Gi, parameters: {hostPath: "secret:paths/data"}}
  - {name: plain, storageClassName: local-host, size: 1Gi, parameters: {hostPath: /srv/data}}
  - {name: config, storageClassName: local-host, size: 1Gi, parameters: {hostPath: "configmap:paths/data"}}
  - {name: other, storageClassName: do, size: 1Gi, parameters: {token: "secret:do/token"}}
  - {name: none, storageClassName: local, size: 1Gi}
services:
  - name: db
    image: postgres:16
    scale: 1
    updateStrategy: recreate
    volumes:
      - name: data
        mountPath: /data
        claimTemplate: {storageClassName: local-host, size: 1Gi, accessMode: ReadWriteOnce, parameters: {hostPath: "secret:paths/data"}}
`), "")
	require.NoError(t, err)
	require.Empty(t, cf.Lint())
	warns := cf.LintWarnings()
	require.Len(t, warns, 3, strings.Join(warns, "\n"))
	assert.Contains(t, warns[0], `Service "db" (ns="default"): volume "data": hostpath-from-secret`)
	assert.Contains(t, warns[1], `Volume "hidden" (ns="default"): hostpath-from-secret`)
	assert.Contains(t, warns[2], `Volume "short" (ns="default"): hostpath-from-secret`)
}
