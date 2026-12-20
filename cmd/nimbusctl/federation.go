package main

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
)

func newClusterCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cluster",
		Short: "Manage the member clusters this control plane federates",
	}

	var apiAddr, token string
	add := &cobra.Command{
		Use:   "add <name>",
		Short: "Add a member cluster (enrolls with it using its join token)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			conn, err := dial(ctx, clientConfig{controlPlaneAddr: controlPlaneAddr, joinToken: joinToken, clientName: clientName})
			if err != nil {
				return err
			}
			defer conn.Close()
			rc, err := v1.NewFederationServiceClient(conn).RegisterCluster(ctx, &v1.RegisterClusterRequest{Name: args[0], ApiAddr: apiAddr, JoinToken: token})
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "cluster/%s added (%s)\n", rc.GetName(), rc.GetApiAddr())
			return nil
		},
	}
	add.Flags().StringVar(&apiAddr, "api-addr", "", "gRPC address of the member's control plane (host:7443)")
	add.Flags().StringVar(&token, "member-join-token", "", "join token of the member cluster")
	add.MarkFlagRequired("api-addr")          //nolint:errcheck
	add.MarkFlagRequired("member-join-token") //nolint:errcheck

	list := &cobra.Command{
		Use:   "list",
		Short: "List member clusters",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			conn, err := dial(ctx, clientConfig{controlPlaneAddr: controlPlaneAddr, joinToken: joinToken, clientName: clientName})
			if err != nil {
				return err
			}
			defer conn.Close()
			resp, err := v1.NewFederationServiceClient(conn).ListClusters(ctx, &v1.ListClustersRequest{})
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tAPI ADDRESS")
			for _, c := range resp.GetItems() {
				fmt.Fprintf(w, "%s\t%s\n", c.GetName(), c.GetApiAddr())
			}
			return w.Flush()
		},
	}

	remove := &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove a member cluster (its workloads keep running there)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			conn, err := dial(ctx, clientConfig{controlPlaneAddr: controlPlaneAddr, joinToken: joinToken, clientName: clientName})
			if err != nil {
				return err
			}
			defer conn.Close()
			if _, err := v1.NewFederationServiceClient(conn).UnregisterCluster(ctx, &v1.UnregisterClusterRequest{Name: args[0]}); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "cluster/%s removed\n", args[0])
			return nil
		},
	}

	cmd.AddCommand(add, list, remove)
	return cmd
}

// parsePlacements reads "paris=3,berlin=1".
func parsePlacements(s string) ([]*v1.FederatedPlacement, error) {
	var out []*v1.FederatedPlacement
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, n, ok := strings.Cut(part, "=")
		replicas, err := strconv.Atoi(n)
		if !ok || name == "" || err != nil || replicas < 0 {
			return nil, fmt.Errorf("invalid placement %q (want cluster=replicas)", part)
		}
		out = append(out, &v1.FederatedPlacement{Cluster: name, Replicas: int32(replicas)})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("--placement is empty")
	}
	return out, nil
}

func newFederateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "federate",
		Short: "Deploy across member clusters",
	}

	var file, placement string
	var failover bool
	apply := &cobra.Command{
		Use:   "apply",
		Short: "Apply a Deployment manifest to several member clusters",
		Long: "Example: nimbusctl federate apply -f web.json --placement paris=3,berlin=1 --failover\n" +
			"0 removes it from a cluster; 0 everywhere stops managing it. The federating cluster then keeps\n" +
			"each member at its count and, with --failover, moves the replicas of a member that stops\n" +
			"answering (3 checks, 30 s apart) to the other placed members until it is back.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			placements, err := parsePlacements(placement)
			if err != nil {
				return err
			}
			raw, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			d := &v1.Deployment{}
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, d); err != nil {
				return fmt.Errorf("parse Deployment manifest: %w", err)
			}
			ctx := context.Background()
			conn, err := dial(ctx, clientConfig{controlPlaneAddr: controlPlaneAddr, joinToken: joinToken, clientName: clientName})
			if err != nil {
				return err
			}
			defer conn.Close()
			resp, err := v1.NewFederationServiceClient(conn).ApplyFederatedDeployment(ctx, &v1.ApplyFederatedDeploymentRequest{Deployment: d, Placements: placements, Failover: failover})
			if err != nil {
				return err
			}
			failed := 0
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "CLUSTER\tREPLICAS\tRESULT")
			for _, r := range resp.GetResults() {
				result := "applied"
				if r.GetReplicas() == 0 {
					result = "removed"
				}
				if r.GetError() != "" {
					result = "error: " + r.GetError()
					failed++
				}
				fmt.Fprintf(w, "%s\t%d\t%s\n", r.GetCluster(), r.GetReplicas(), result)
			}
			w.Flush() //nolint:errcheck
			if failed > 0 {
				return fmt.Errorf("%d of %d clusters failed", failed, len(resp.GetResults()))
			}
			return nil
		},
	}
	apply.Flags().StringVarP(&file, "file", "f", "", "Deployment manifest (JSON)")
	apply.Flags().StringVar(&placement, "placement", "", "replicas per member cluster, e.g. paris=3,berlin=1")
	apply.Flags().BoolVar(&failover, "failover", false, "move the replicas of an unreachable member to the others until it returns")
	apply.MarkFlagRequired("file")      //nolint:errcheck
	apply.MarkFlagRequired("placement") //nolint:errcheck

	var namespace string
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show deployments across member clusters",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			conn, err := dial(ctx, clientConfig{controlPlaneAddr: controlPlaneAddr, joinToken: joinToken, clientName: clientName})
			if err != nil {
				return err
			}
			defer conn.Close()
			resp, err := v1.NewFederationServiceClient(conn).ListFederatedDeployments(ctx, &v1.ListFederatedDeploymentsRequest{Namespace: namespace})
			if err != nil {
				return err
			}
			type row struct{ deployment, cluster, text string }
			var rows []row
			for _, r := range resp.GetResults() {
				if r.GetError() != "" {
					rows = append(rows, row{"-", r.GetCluster(), "unreachable: " + r.GetError()})
					continue
				}
				for _, d := range r.GetItems() {
					rows = append(rows, row{d.GetMetadata().GetName(), r.GetCluster(),
						fmt.Sprintf("%d/%d ready  %s", d.GetStatus().GetReadyReplicas(), d.GetSpec().GetReplicas(), d.GetStatus().GetMessage())})
				}
			}
			sort.Slice(rows, func(i, j int) bool {
				if rows[i].deployment != rows[j].deployment {
					return rows[i].deployment < rows[j].deployment
				}
				return rows[i].cluster < rows[j].cluster
			})
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "DEPLOYMENT\tCLUSTER\tSTATUS")
			for _, r := range rows {
				fmt.Fprintf(w, "%s\t%s\t%s\n", r.deployment, r.cluster, r.text)
			}
			if err := w.Flush(); err != nil {
				return err
			}
			if len(resp.GetPlans()) > 0 {
				fmt.Fprintln(cmd.OutOrStdout())
				w = tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
				fmt.Fprintln(w, "MANAGED\tFAILOVER\tPLACEMENT\tSTATE")
				for _, p := range resp.GetPlans() {
					var parts []string
					for _, c := range p.GetClusters() {
						mark := ""
						if !c.GetReachable() {
							mark = " (unreachable)"
						}
						parts = append(parts, fmt.Sprintf("%s=%d%s", c.GetCluster(), c.GetReplicas(), mark))
					}
					if len(parts) == 0 {
						for _, pl := range p.GetPlacements() {
							parts = append(parts, fmt.Sprintf("%s=%d", pl.GetCluster(), pl.GetReplicas()))
						}
					}
					fmt.Fprintf(w, "%s\t%v\t%s\t%s\n", p.GetDeployment().GetMetadata().GetName(), p.GetFailover(), strings.Join(parts, ", "), p.GetMessage())
				}
				return w.Flush()
			}
			return nil
		},
	}
	statusCmd.Flags().StringVarP(&namespace, "namespace", "n", "default", "namespace")

	cmd.AddCommand(apply, statusCmd)
	return cmd
}
