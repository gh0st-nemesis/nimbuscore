package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
)

// editorCommand picks the user's editor: $NIMBUS_EDITOR, $VISUAL, $EDITOR,
// then a platform default.
func editorCommand() []string {
	for _, env := range []string{"NIMBUS_EDITOR", "VISUAL", "EDITOR"} {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			return strings.Fields(v)
		}
	}
	if runtime.GOOS == "windows" {
		return []string{"notepad"}
	}
	return []string{"vi"}
}

func newEditCmd() *cobra.Command {
	var namespace string
	cmd := &cobra.Command{
		Use:   "edit <deployment|service> <name>",
		Short: "Edit a resource in your editor and apply the result",
		Long: "Opens the resource as JSON in $NIMBUS_EDITOR, $VISUAL or $EDITOR. Saving applies the change;\n" +
			"leaving the file unchanged (or emptying it) cancels. Status fields are ignored on apply.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			conn, err := dial(ctx, clientConfig{controlPlaneAddr: controlPlaneAddr, joinToken: joinToken, clientName: clientName})
			if err != nil {
				return err
			}
			defer conn.Close()

			msg, kind, err := fetchResource(ctx, conn, args[0], namespace, args[1])
			if err != nil {
				return err
			}
			if kind != "Deployment" && kind != "Service" {
				return fmt.Errorf("edit supports deployments and services (pods are managed by their deployment, nodes by their agent)")
			}
			original, err := manifestJSON(msg, kind)
			if err != nil {
				return err
			}

			f, err := os.CreateTemp("", "nimbusctl-edit-*.json")
			if err != nil {
				return err
			}
			path := f.Name()
			defer os.Remove(path)
			if _, err := f.Write(original); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}

			editor := editorCommand()
			ed := exec.Command(editor[0], append(editor[1:], path)...)
			ed.Stdin, ed.Stdout, ed.Stderr = os.Stdin, os.Stdout, os.Stderr
			if err := ed.Run(); err != nil {
				return fmt.Errorf("editor %q: %w", strings.Join(editor, " "), err)
			}

			edited, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if len(bytes.TrimSpace(edited)) == 0 || bytes.Equal(bytes.TrimSpace(edited), bytes.TrimSpace(original)) {
				fmt.Fprintln(cmd.OutOrStdout(), "edit cancelled, no changes made")
				return nil
			}

			unmarshal := protojson.UnmarshalOptions{DiscardUnknown: true}
			switch kind {
			case "Deployment":
				d := &v1.Deployment{}
				if err := unmarshal.Unmarshal(edited, d); err != nil {
					return fmt.Errorf("parse edited Deployment (your changes are lost, nothing was applied): %w", err)
				}
				if d.GetMetadata().GetName() != args[1] {
					return fmt.Errorf("renaming is not supported by edit (metadata.name must stay %q)", args[1])
				}
				d.Status = nil
				if _, err := v1.NewDeploymentServiceClient(conn).CreateDeployment(ctx, &v1.CreateDeploymentRequest{Deployment: d}); err != nil {
					return err
				}
			case "Service":
				s := &v1.Service{}
				if err := unmarshal.Unmarshal(edited, s); err != nil {
					return fmt.Errorf("parse edited Service (your changes are lost, nothing was applied): %w", err)
				}
				if s.GetMetadata().GetName() != args[1] {
					return fmt.Errorf("renaming is not supported by edit (metadata.name must stay %q)", args[1])
				}
				s.Status = nil
				if _, err := v1.NewServiceServiceClient(conn).CreateService(ctx, &v1.CreateServiceRequest{Service: s}); err != nil {
					return err
				}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s/%s edited\n", strings.ToLower(kind), args[1])
			return nil
		},
	}
	cmd.Flags().StringVarP(&namespace, "namespace", "n", "default", "namespace of the resource")
	return cmd
}
