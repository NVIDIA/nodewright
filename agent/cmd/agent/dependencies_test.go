// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// allowedModules is every third-party module the agent binary may link. The
// agent runs as root on every node, so each entry is a deliberate choice.
var allowedModules = []string{
	"github.com/santhosh-tekuri/jsonschema/v6",
	"golang.org/x/text",
}

func TestAgentCommand(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Agent Command Suite")
}

var _ = Describe("agent binary", func() {
	// Build tags can change what the agent links, so check each platform it ships for.
	DescribeTable("links only the allowed third-party modules", func(ctx SpecContext, arch string) {
		command := exec.CommandContext(ctx, "go", "list", "-mod=vendor", "-buildvcs=false", "-deps",
			"-f", "{{if and .Module (not .Module.Main)}}{{.Module.Path}}{{end}}", ".")
		command.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
		command.Stderr = GinkgoWriter
		output, err := command.Output()
		Expect(err).NotTo(HaveOccurred())

		linked := strings.Fields(string(output))
		slices.Sort(linked)
		Expect(slices.Compact(linked)).To(ConsistOf(allowedModules),
			"the modules linked into the linux/%s agent changed; if that is intended, update allowedModules", arch)
	},
		Entry("on linux/amd64", "amd64"),
		Entry("on linux/arm64", "arm64"),
	)
})
