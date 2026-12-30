/*
 * SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 * SPDX-License-Identifier: Apache-2.0
 *
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 * http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package controller

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

var webhookSecretNameValue = regexp.MustCompile(`(- name: WEBHOOK_SECRET_NAME\n\s+value: )\S+`)

func kustomizeBin() string {
	if k := os.Getenv("KUSTOMIZE"); k != "" {
		return k
	}
	return filepath.Join("..", "..", "bin", "kustomize")
}

// kustomizeBuild returns the objects that `kustomize build dir` renders.
func kustomizeBuild(dir string) []*unstructured.Unstructured {
	var stdout, stderr bytes.Buffer
	buildCtx, cancelBuild := context.WithTimeout(ctx, time.Minute)
	defer cancelBuild()
	cmd := exec.CommandContext(buildCtx, kustomizeBin(), "build", dir)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	ExpectWithOffset(1, cmd.Run()).To(Succeed(), stderr.String())

	dec := utilyaml.NewYAMLOrJSONDecoder(&stdout, 4096)
	var objs []*unstructured.Unstructured
	for {
		u := &unstructured.Unstructured{}
		err := dec.Decode(&u.Object)
		if errors.Is(err, io.EOF) {
			return objs
		}
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		if len(u.Object) > 0 {
			objs = append(objs, u)
		}
	}
}

// findRendered converts the one rendered object of this kind and name into out.
func findRendered(objs []*unstructured.Unstructured, kind, name string, out any) {
	i := slices.IndexFunc(objs, func(u *unstructured.Unstructured) bool {
		return u.GetKind() == kind && u.GetName() == name
	})
	ExpectWithOffset(1, i).To(BeNumerically(">=", 0), "kustomize rendered no %s named %s", kind, name)
	ExpectWithOffset(1, runtime.DefaultUnstructuredConverter.FromUnstructured(objs[i].Object, out)).To(Succeed())
}

var _ = Describe("kustomize install", func() {
	// The Role grants access to the webhook Secret by name. The generated Role already
	// names the default Secret, so only a renamed one shows that config/default copies
	// WEBHOOK_SECRET_NAME into it.
	It("grants the operator access to a renamed webhook Secret", func() {
		const renamed = "renamed-webhook-cert"

		config := filepath.Join(GinkgoT().TempDir(), "config")
		Expect(os.CopyFS(config, os.DirFS(filepath.Join("..", "..", "config")))).To(Succeed())

		managerYAML := filepath.Join(config, "manager", "manager.yaml")
		manifest, err := os.ReadFile(managerYAML)
		Expect(err).NotTo(HaveOccurred())
		Expect(webhookSecretNameValue.FindAll(manifest, -1)).To(HaveLen(1))
		manifest = webhookSecretNameValue.ReplaceAll(manifest, []byte("${1}"+renamed))
		Expect(os.WriteFile(managerYAML, manifest, 0o600)).To(Succeed())

		objs := kustomizeBuild(filepath.Join(config, "default"))

		var deployment appsv1.Deployment
		findRendered(objs, "Deployment", "nodewright-controller-manager", &deployment)
		var envNames []string
		for _, c := range deployment.Spec.Template.Spec.Containers {
			for _, e := range c.Env {
				if e.Name == "WEBHOOK_SECRET_NAME" {
					envNames = append(envNames, e.Value)
				}
			}
		}
		Expect(envNames).To(Equal([]string{renamed}))

		var role rbacv1.Role
		findRendered(objs, "Role", "nodewright-manager-role", &role)
		namedRules := 0
		for _, rule := range role.Rules {
			// A create request carries no name to match, so create has a rule without one.
			if !slices.Contains(rule.Resources, "secrets") || slices.Equal(rule.Verbs, []string{"create"}) {
				continue
			}
			Expect(rule.ResourceNames).To(Equal([]string{renamed}), "rule for %v", rule.Verbs)
			namedRules++
		}
		Expect(namedRules).To(BeNumerically(">", 0), "the Role has no rule for the named Secret")
	})
})
