package main

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
)

func newLogsCmd() *cobra.Command {
	var namespace string
	var tail int32
	var build bool
	cmd := &cobra.Command{
		Use:   "logs <pod>",
		Short: "Print the logs of a pod (or, with --build, of its image build)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			conn, err := dial(ctx, clientConfig{controlPlaneAddr: controlPlaneAddr, joinToken: joinToken, clientName: clientName})
			if err != nil {
				return err
			}
			defer conn.Close()

			resp, err := v1.NewLogServiceClient(conn).GetPodLogs(ctx, &v1.GetPodLogsRequest{
				Namespace: namespace,
				Name:      args[0],
				Tail:      tail,
				Build:     build,
			})
			if err != nil {
				return err
			}
			fmt.Fprint(cmd.OutOrStdout(), resp.GetContent())
			return nil
		},
	}
	cmd.Flags().StringVarP(&namespace, "namespace", "n", "default", "namespace of the pod")
	cmd.Flags().Int32Var(&tail, "tail", 200, "number of trailing lines to print")
	cmd.Flags().BoolVar(&build, "build", false, "print the image build log (pods deployed from a Git repo)")
	return cmd
}
