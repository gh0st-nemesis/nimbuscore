package main

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
)

// fetchResource returns the full object of the given kind, or an error
// naming the supported kinds.
func fetchResource(ctx context.Context, conn *grpc.ClientConn, kind, namespace, name string) (proto.Message, string, error) {
	switch kind {
	case "pod", "pods":
		m, err := v1.NewPodServiceClient(conn).GetPod(ctx, &v1.GetPodRequest{Namespace: namespace, Name: name})
		return m, "Pod", err
	case "deployment", "deployments", "deploy":
		m, err := v1.NewDeploymentServiceClient(conn).GetDeployment(ctx, &v1.GetDeploymentRequest{Namespace: namespace, Name: name})
		return m, "Deployment", err
	case "service", "services", "svc":
		m, err := v1.NewServiceServiceClient(conn).GetService(ctx, &v1.GetServiceRequest{Namespace: namespace, Name: name})
		return m, "Service", err
	case "node", "nodes":
		m, err := v1.NewNodeServiceClient(conn).GetNode(ctx, &v1.GetNodeRequest{Name: name})
		return m, "Node", err
	default:
		return nil, "", fmt.Errorf("unknown resource %q (supported: pod, deployment, service, node)", kind)
	}
}

// manifestJSON renders msg as an indented manifest with its "kind", the
// format nimbusctl apply reads back.
func manifestJSON(msg proto.Message, kind string) ([]byte, error) {
	body, err := protojson.MarshalOptions{Multiline: true, Indent: "  ", UseProtoNames: true}.Marshal(msg)
	if err != nil {
		return nil, err
	}
	// Prepend "kind" to the object protojson produced.
	if len(body) < 2 || body[0] != '{' {
		return nil, fmt.Errorf("unexpected JSON for %s", kind)
	}
	rest := body[1:]
	sep := ","
	if len(rest) > 0 && (rest[0] == '}' || (len(rest) > 1 && rest[0] == '\n' && rest[1] == '}')) {
		sep = ""
	}
	return append([]byte(fmt.Sprintf("{\n  \"kind\": %q%s", kind, sep)), rest...), nil
}

func newDescribeCmd() *cobra.Command {
	var namespace string
	cmd := &cobra.Command{
		Use:   "describe <pod|deployment|service|node> <name>",
		Short: "Show the full definition and status of a resource",
		Args:  cobra.ExactArgs(2),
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
			out, err := manifestJSON(msg, kind)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), string(out))
			return nil
		},
	}
	cmd.Flags().StringVarP(&namespace, "namespace", "n", "default", "namespace of the resource (ignored for nodes)")
	return cmd
}
