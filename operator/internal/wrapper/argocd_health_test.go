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

package wrapper

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	lua "github.com/yuin/gopher-lua"
)

var _ = DescribeTable("Argo CD NodeWright health", func(object, health, message string) {
	vm := lua.NewState(lua.Options{SkipOpenLibs: true})
	defer vm.Close()

	// Argo CD restricts health scripts by default. Omit its custom OS library.
	for _, lib := range []struct {
		name string
		open lua.LGFunction
	}{
		{lua.LoadLibName, lua.OpenPackage},
		{lua.BaseLibName, lua.OpenBase},
		{lua.TabLibName, lua.OpenTable},
	} {
		vm.Push(vm.NewFunction(lib.open))
		vm.Push(lua.LString(lib.name))
		vm.Call(1, 0)
	}

	Expect(vm.DoString("obj = " + object)).To(Succeed())
	Expect(vm.DoFile("../../../docs/getting-started/argocd/nodewright-health.lua")).To(Succeed())
	result := vm.Get(-1)
	Expect(result.Type()).To(Equal(lua.LTTable))
	Expect(vm.GetField(result, "status")).To(Equal(lua.LString(health)))
	Expect(vm.GetField(result, "message").String()).To(ContainSubstring(message))
},
	Entry("current Ready", `{metadata={generation=2},status={status="complete",conditions={
		{type="Other"}, {type="Ready",status="True",observedGeneration=2}}}}`, "Healthy", "Ready"),
	Entry("stale Ready despite top-level observation", `{metadata={generation=2},status={status="complete",
		observedGeneration=2,conditions={{type="Ready",status="True",observedGeneration=1}}}}`, "Progressing", "generation"),
	Entry("missing generations", `{status={conditions={{type="Ready",status="True"}}}}`, "Progressing", "generation"),
	Entry("not ready", `{metadata={generation=2},status={status="in_progress",conditions={
		{type="Ready",status="False",observedGeneration=2,message="Applying packages"}}}}`, "Progressing", "Applying packages"),
	Entry("complete without Ready", `{status={status="complete"}}`, "Progressing", "complete"),
	Entry("blocked", `{status={status="blocked"}}`, "Progressing", "blocked"),
	Entry("waiting", `{status={status="waiting"}}`, "Progressing", "waiting"),
	Entry("unknown", `{status={status="unknown"}}`, "Progressing", "unknown"),
	Entry("erroring", `{metadata={generation=2},status={status="erroring",conditions={
		{type="Ready",status="False",observedGeneration=2,message="One or more nodes are failing"}}}}`, "Degraded", "erroring"),
	Entry("paused", `{metadata={generation=2},status={status="paused",conditions={
		{type="Ready",status="True",observedGeneration=2}}}}`, "Suspended", "paused"),
	Entry("disabled", `{status={status="disabled"}}`, "Suspended", "disabled"),
	Entry("missing status", `{}`, "Progressing", "Waiting"),
	Entry("invalid status", `{status=false}`, "Progressing", "Waiting"),
	Entry("invalid conditions", `{status={conditions="bad"}}`, "Progressing", "Waiting"),
	Entry("invalid entries", `{metadata=1,status={conditions={false, {}}}}`, "Progressing", "Waiting"),
)
