package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/types"
	"github.com/spf13/cobra"
)

// volumeDeleter is the part of client.VolumeClient that a delete needs.
type volumeDeleter interface {
	GetVolume(namespace, name string) (*types.Volume, error)
	DeleteVolume(namespace, name string, opts client.DeleteVolumeOptions) error
}

type volumeDeleteOptions struct {
	force, yes, abandonStorage bool
}

func (o *volumeDeleteOptions) addFlags(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&o.force, "force", false, "Delete even while an instance uses the volume (data-loss risk)")
	cmd.Flags().BoolVar(&o.yes, "yes", false, "Confirm deleting a volume that is kept")
	cmd.Flags().BoolVar(&o.abandonStorage, "abandon-storage", false, "Delete only Rune's record of the volume, and leave its storage")
}

// deleteVolume deletes a volume by name. It asks first if the volume is kept.
func deleteVolume(vc volumeDeleter, ns, name string, o volumeDeleteOptions, in io.Reader, terminal bool) error {
	opts := client.DeleteVolumeOptions{Force: o.force, AbandonStorage: o.abandonStorage}
	v, err := vc.GetVolume(ns, name)
	switch {
	case o.abandonStorage:
	case err != nil:
		// Without --yes the server refuses a kept one, and says what would be lost.
		opts.ConfirmKept = o.yes
	case v.Kept != nil:
		ok, err := confirmDeleteKept(v, o.yes, in, terminal)
		if err != nil || !ok {
			return err
		}
		opts.ConfirmKept = true
	}
	if err := vc.DeleteVolume(ns, name, opts); err != nil {
		return err
	}
	fmt.Printf("Volume %s/%s deleted\n", ns, name)
	if o.abandonStorage && err == nil {
		fmt.Println(storageLeft(v))
	}
	return nil
}

func storageLeft(v *types.Volume) string {
	if v.Handle == "" {
		return "Rune had no storage on record for it"
	}
	return fmt.Sprintf("Its storage is still there: %s (storage class %s)", v.Handle, emptyDash(v.StorageClassName))
}

// confirmDeleteKept says what deleting v, which is kept, does, and
// asks for it unless yes is set.
func confirmDeleteKept(v *types.Volume, yes bool, in io.Reader, terminal bool) (bool, error) {
	size := ""
	if v.Size != "" {
		size = " (" + v.Size + ")"
	}
	fmt.Printf("Volume %s%s is kept %s.\n", v, size, v.Kept.Why())
	switch {
	case v.Handle == "":
		fmt.Println("Rune has no storage on record for it.")
	case v.Kept.ReclaimPolicy == types.ReclaimPolicyDelete:
		fmt.Printf("Deleting it destroys its storage, with all data: %s\n", v.Handle)
		fmt.Println("With --abandon-storage, only Rune's record of it goes.")
	default:
		fmt.Printf("Deleting it leaves its storage, but Rune no longer knows about it: %s\n", v.Handle)
	}
	if yes {
		return true, nil
	}
	if !terminal {
		return false, fmt.Errorf("nothing was deleted. To confirm without a terminal, run 'rune volume delete %s -n %s --yes'", v.Name, v.Namespace)
	}
	fmt.Print("Delete it? (y/N): ")
	line, err := readLine(in)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	}
	fmt.Println("Deletion cancelled.")
	return false, nil
}

func newVolumeDeleteCmd() *cobra.Command {
	var ns string
	var opts volumeDeleteOptions
	cmd := &cobra.Command{
		Use:     "delete <name>",
		Aliases: []string{"remove", "rm"},
		Short:   "Delete a volume by name",
		Long: `Delete the named Volume row. The driver's reclaimPolicy then determines
whether the underlying storage is destroyed (delete) or left in place
(retain). Operator-owned volumes (no OwnerService) follow the row's own
reclaimPolicy.

Deleting unmounts the volume, so it is refused while an instance that may
be running uses it. Pass --force to delete it anyway (data-loss risk).

For a volume that is kept, e.g. by 'rune release delete
--keep-volumes', the command says what is lost and asks first. Without a
terminal, it needs --yes.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ns = effectiveCmdNS(ns)
			api, err := newAPIClient("", "")
			if err != nil {
				return err
			}
			defer api.Close()
			return deleteVolume(client.NewVolumeClient(api), ns, args[0], opts, os.Stdin, isInteractive())
		},
	}
	cmd.Flags().StringVarP(&ns, "namespace", "n", "default", "Namespace")
	opts.addFlags(cmd)
	return cmd
}
