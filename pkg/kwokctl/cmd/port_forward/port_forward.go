/*
Copyright 2024 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package port_forward implements the `port-forward` command
package port_forward

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"sigs.k8s.io/kwok/pkg/config"
	"sigs.k8s.io/kwok/pkg/kwokctl/runtime"
	"sigs.k8s.io/kwok/pkg/log"
	utilspath "sigs.k8s.io/kwok/pkg/utils/path"
)

type flagpole struct {
	Name    string
	Address []string
}

// NewCommand returns a new cobra.Command for forwarding the port
func NewCommand(ctx context.Context) *cobra.Command {
	flags := &flagpole{}
	cmd := &cobra.Command{
		Args:    cobra.ExactArgs(2),
		Use:     "port-forward [component] [local-port]:[port-name]",
		Short:   "Forward one local ports to a component",
		GroupID: "cluster",
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if len(args) != 0 {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			flags.Name = config.DefaultCluster
			name := flags.Name
			workdir := utilspath.Join(config.ClustersDir, flags.Name)

			logger := log.FromContext(ctx)
			logger = logger.With(
				"cluster", flags.Name,
			)
			ctx = log.NewContext(ctx, logger)

			rt, err := runtime.DefaultRegistry.Load(ctx, name, workdir)
			if err != nil {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}

			components, err := rt.ListComponents(ctx)
			if err != nil {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}

			list := []string{}

			for _, component := range components {
				list = append(list, component.Name)
			}
			return list, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			flags.Name = config.DefaultCluster
			return runE(ctx, flags, args)
		},
	}
	cmd.Flags().StringSliceVar(&flags.Address, "address", []string{"localhost"}, "Addresses to listen on (comma separated). Only accepts IP addresses or localhost as a value. When localhost is supplied, kwokctl will try to bind on both 127.0.0.1 and ::1 and will fail if neither of these addresses are available to bind.")
	return cmd
}

func runE(ctx context.Context, flags *flagpole, args []string) error {
	name := flags.Name
	workdir := path.Join(config.ClustersDir, flags.Name)

	logger := log.FromContext(ctx)
	logger = logger.With(
		"cluster", flags.Name,
	)
	ctx = log.NewContext(ctx, logger)

	rt, err := runtime.DefaultRegistry.Load(ctx, name, workdir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			logger.Warn("Cluster does not exist")
		}
		return err
	}

	hostPort, containerPort, err := splitParts(args[1])
	if err != nil {
		return err
	}

	port, err := parseLocalPort(hostPort)
	if err != nil {
		return err
	}

	cancel, err := rt.PortForward(ctx, args[0], containerPort, port, flags.Address)
	if err != nil {
		return err
	}

	defer cancel()
	<-ctx.Done()

	return nil
}

func parseLocalPort(raw string) (uint32, error) {
	port, err := strconv.ParseUint(raw, 10, 16)
	return uint32(port), err
}

func splitParts(rawport string) (hostPort string, containerPort string, err error) {
	parts := strings.Split(rawport, ":")
	n := len(parts)

	switch n {
	case 2:
		return parts[0], parts[1], nil
	default:
		return "", "", fmt.Errorf("unsupported port format: %s", rawport)
	}
}
