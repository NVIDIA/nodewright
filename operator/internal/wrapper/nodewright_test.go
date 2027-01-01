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

package wrapper

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"time"

	"github.com/NVIDIA/nodewright/operator/api/nodewright/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("Skyhook wrapper tests", func() {
	It("Should get config updates", func() {
		skyhook := &Skyhook{
			NodeWright: &v1alpha1.NodeWright{
				Status: v1alpha1.NodeWrightStatus{
					ConfigUpdates: map[string][]string{
						"foo": {
							"changed",
						},
						"bar": {
							"changed",
						},
					},
				},
			},
			Updated: false,
		}

		Expect(skyhook.GetConfigUpdates()).To(BeEquivalentTo(map[string][]string{
			"foo": {
				"changed",
			},
			"bar": {
				"changed",
			},
		}))

		skyhook = &Skyhook{
			NodeWright: &v1alpha1.NodeWright{
				Status: v1alpha1.NodeWrightStatus{},
			},
			Updated: false,
		}

		Expect(skyhook.GetConfigUpdates()).To(BeNil())
	})

	It("Should add config updates", func() {
		skyhook := &Skyhook{
			NodeWright: &v1alpha1.NodeWright{},
			Updated:    false,
		}

		skyhook.AddConfigUpdates("foo", "changed")
		Expect(skyhook.Status.ConfigUpdates).To(BeEquivalentTo(map[string][]string{
			"foo": {
				"changed",
			},
		}))

		skyhook.AddConfigUpdates("foo", "added")
		skyhook.AddConfigUpdates("bar", "changed")

		Expect(skyhook.Status.ConfigUpdates).To(BeEquivalentTo(map[string][]string{
			"foo": {
				"changed",
				"added",
			},
			"bar": {
				"changed",
			},
		}))

		skyhook.AddConfigUpdates("foo", "added", "changed")

		Expect(skyhook.Status.ConfigUpdates).To(BeEquivalentTo(map[string][]string{
			"foo": {
				"changed",
				"added",
			},
			"bar": {
				"changed",
			},
		}))
	})

	It("Should remove config updates on a per-package basis", func() {
		skyhook := &Skyhook{
			NodeWright: &v1alpha1.NodeWright{
				Status: v1alpha1.NodeWrightStatus{},
			},
			Updated: false,
		}

		skyhook.RemoveConfigUpdates("foo")
		skyhook.RemoveConfigUpdates("")
		Expect(skyhook.Status.ConfigUpdates).To(BeNil())

		skyhook = &Skyhook{
			NodeWright: &v1alpha1.NodeWright{
				Status: v1alpha1.NodeWrightStatus{
					ConfigUpdates: map[string][]string{
						"foo": {
							"changed",
							"again",
						},
						"bar": {
							"changed",
							"again",
						},
					},
				},
			},
			Updated: false,
		}

		skyhook.RemoveConfigUpdates("foo")
		Expect(skyhook.Status.ConfigUpdates).To(BeEquivalentTo(map[string][]string{
			"bar": {
				"changed",
				"again",
			},
		}))
	})

	It("Should get config interrupts", func() {
		skyhook := &Skyhook{
			NodeWright: &v1alpha1.NodeWright{},
			Updated:    false,
		}

		Expect(skyhook.GetConfigInterrupts()).To(BeEquivalentTo(map[string][]*v1alpha1.Interrupt{}))

		skyhook = &Skyhook{
			NodeWright: &v1alpha1.NodeWright{
				Spec: v1alpha1.NodeWrightSpec{
					Packages: v1alpha1.Packages{
						"foo": v1alpha1.Package{
							PackageRef: v1alpha1.PackageRef{
								Name:    "foo",
								Version: "1.1.2",
							},
						},
						"bar": v1alpha1.Package{
							PackageRef: v1alpha1.PackageRef{
								Name:    "bar",
								Version: "3",
							},
							ConfigInterrupts: map[string]v1alpha1.Interrupt{
								"run.sh": {
									Type: v1alpha1.REBOOT,
								},
								"check.sh": {
									Type:     v1alpha1.SERVICE,
									Services: []string{"cron", "foo"},
								},
							},
						},
					},
				},
				Status: v1alpha1.NodeWrightStatus{
					ConfigUpdates: map[string][]string{
						"bar": {
							"run.sh",
						},
						"foo": {
							"check.sh",
						},
					},
				},
			},
			Updated: false,
		}

		Expect(skyhook.GetConfigInterrupts()).To(BeEquivalentTo(map[string][]*v1alpha1.Interrupt{
			"bar": {
				{
					Type: v1alpha1.REBOOT,
				},
			},
		}))

		skyhook = &Skyhook{
			NodeWright: &v1alpha1.NodeWright{
				Spec: v1alpha1.NodeWrightSpec{
					Packages: v1alpha1.Packages{
						"foo": v1alpha1.Package{
							PackageRef: v1alpha1.PackageRef{
								Name:    "foo",
								Version: "1.1.2",
							},
						},
						"bar": v1alpha1.Package{
							PackageRef: v1alpha1.PackageRef{
								Name:    "bar",
								Version: "3",
							},
							ConfigInterrupts: map[string]v1alpha1.Interrupt{
								"run.sh": {
									Type: v1alpha1.REBOOT,
								},
								"check.sh": {
									Type:     v1alpha1.SERVICE,
									Services: []string{"cron", "foo"},
								},
								"foobar.sh": {
									Type:     v1alpha1.SERVICE,
									Services: []string{"testing"},
								},
							},
						},
					},
				},
				Status: v1alpha1.NodeWrightStatus{
					ConfigUpdates: map[string][]string{
						"bar": {
							"run.sh",
							"check.sh",
							"foobar.sh",
						},
						"foo": {
							"check.sh",
						},
					},
				},
			},
			Updated: false,
		}

		Expect(skyhook.GetConfigInterrupts()).To(BeEquivalentTo(map[string][]*v1alpha1.Interrupt{
			"bar": {
				{
					Type: v1alpha1.REBOOT,
				},
				{
					Type:     v1alpha1.SERVICE,
					Services: []string{"cron", "foo"},
				},
				{
					Type:     v1alpha1.SERVICE,
					Services: []string{"testing"},
				},
			},
		}))
	})

	Context("RemoveNodePriority", func() {
		It("should delete node and increment offset", func() {
			skyhook := &Skyhook{
				NodeWright: &v1alpha1.NodeWright{
					Status: v1alpha1.NodeWrightStatus{
						NodePriority: map[string]metav1.Time{
							"node-1": metav1.Now(),
							"node-2": metav1.Now(),
						},
					},
				},
			}

			skyhook.RemoveNodePriority("node-1")
			Expect(skyhook.Status.NodePriority).NotTo(HaveKey("node-1"))
			Expect(skyhook.Status.NodePriority).To(HaveKey("node-2"))
			Expect(skyhook.Status.NodeOrderOffset).To(Equal(1))
			Expect(skyhook.Updated).To(BeTrue())
		})

		It("should be a no-op for missing node", func() {
			skyhook := &Skyhook{
				NodeWright: &v1alpha1.NodeWright{
					Status: v1alpha1.NodeWrightStatus{
						NodePriority: map[string]metav1.Time{
							"node-1": metav1.Now(),
						},
					},
				},
			}

			skyhook.RemoveNodePriority("node-missing")
			Expect(skyhook.Status.NodePriority).To(HaveKey("node-1"))
			Expect(skyhook.Status.NodeOrderOffset).To(Equal(0))
			Expect(skyhook.Updated).To(BeFalse())
		})

		It("should be a no-op for nil map", func() {
			skyhook := &Skyhook{
				NodeWright: &v1alpha1.NodeWright{},
			}

			skyhook.RemoveNodePriority("node-1")
			Expect(skyhook.Status.NodeOrderOffset).To(Equal(0))
			Expect(skyhook.Updated).To(BeFalse())
		})
	})

	Context("NodeOrder", func() {
		It("should return offset + position for node in priority", func() {
			now := time.Now()
			skyhook := &Skyhook{
				NodeWright: &v1alpha1.NodeWright{
					Status: v1alpha1.NodeWrightStatus{
						NodeOrderOffset: 3,
						NodePriority: map[string]metav1.Time{
							"node-a": metav1.NewTime(now),
							"node-b": metav1.NewTime(now.Add(1 * time.Second)),
						},
					},
				},
			}

			Expect(skyhook.NodeOrder("node-a")).To(Equal(3)) // offset 3 + index 0
			Expect(skyhook.NodeOrder("node-b")).To(Equal(4)) // offset 3 + index 1
		})

		It("should use name as tiebreaker for same timestamps", func() {
			now := time.Now()
			skyhook := &Skyhook{
				NodeWright: &v1alpha1.NodeWright{
					Status: v1alpha1.NodeWrightStatus{
						NodePriority: map[string]metav1.Time{
							"node-b": metav1.NewTime(now),
							"node-a": metav1.NewTime(now),
						},
					},
				},
			}

			Expect(skyhook.NodeOrder("node-a")).To(Equal(0)) // a before b
			Expect(skyhook.NodeOrder("node-b")).To(Equal(1))
		})

		It("should not change for the remaining nodes when one is removed", func() {
			now := metav1.Now()
			skyhook := &Skyhook{
				NodeWright: &v1alpha1.NodeWright{
					Status: v1alpha1.NodeWrightStatus{
						NodePriority: map[string]metav1.Time{"node-a": now, "node-b": now, "node-c": now},
					},
				},
			}

			skyhook.RemoveNodePriority("node-b")
			Expect(skyhook.NodeOrder("node-a")).To(Equal(0))
			Expect(skyhook.NodeOrder("node-c")).To(Equal(2))

			skyhook.RemoveNodePriority("node-c")
			Expect(skyhook.NodeOrder("node-a")).To(Equal(0))
		})

		It("should keep the order of nodes picked by an older operator", func() {
			now := metav1.Now()
			skyhook := &Skyhook{
				NodeWright: &v1alpha1.NodeWright{
					Status: v1alpha1.NodeWrightStatus{
						NodeOrderOffset: 4,
						NodePriority:    map[string]metav1.Time{"node-a": now, "node-b": now, "node-c": now},
					},
				},
			}

			skyhook.RemoveNodePriority("node-a")
			skyhook.AddNodePriorities([]string{"node-0"}, now)
			Expect(skyhook.NodeOrder("node-b")).To(Equal(5))
			Expect(skyhook.NodeOrder("node-c")).To(Equal(6))
			Expect(skyhook.NodeOrder("node-0")).To(Equal(7))
		})

		It("should restart from 0 when a reset left finished orders behind", func() {
			skyhook := &Skyhook{
				NodeWright: &v1alpha1.NodeWright{
					Status: v1alpha1.NodeWrightStatus{NodeOrderOffset: 7, NodeOrderFinished: "5-6"},
				},
			}

			skyhook.Status.NodeOrderOffset = 0
			skyhook.AddNodePriorities([]string{"node-b", "node-a"}, metav1.Now())
			Expect(skyhook.Status.NodeOrderFinished).To(BeEmpty())
			Expect(skyhook.NodeOrder("node-a")).To(Equal(0))
			Expect(skyhook.NodeOrder("node-b")).To(Equal(1))
		})

		It("should restart from 0 when a pass saved a pick over a reset that left finished orders behind", func() {
			now := metav1.Now()
			skyhook := &Skyhook{
				NodeWright: &v1alpha1.NodeWright{
					Status: v1alpha1.NodeWrightStatus{
						NodePriority:      map[string]metav1.Time{"node-a": now, "node-b": now},
						NodeOrderFinished: "5-6",
					},
				},
			}

			Expect(skyhook.NodeOrder("node-a")).To(Equal(0))
			Expect(skyhook.NodeOrder("node-b")).To(Equal(1))
			skyhook.RemoveNodePriority("node-b")
			Expect(skyhook.NodeOrder("node-a")).To(Equal(0))
			Expect(skyhook.Status.NodeOrderFinished).To(Equal("1"))
		})

		It("should store finished orders as ranges until the lower ones finish", func() {
			skyhook := &Skyhook{NodeWright: &v1alpha1.NodeWright{}}
			names := make([]string, 10)
			for i := range names {
				names[i] = fmt.Sprintf("node-%d", i)
			}
			skyhook.AddNodePriorities(names, metav1.Now())

			for _, step := range []struct {
				remove   int
				finished string
			}{
				{5, "5"}, {3, "3,5"}, {4, "3-5"}, {6, "3-6"}, {9, "3-6,9"}, {2, "2-6,9"},
				{0, "2-6,9"}, {1, "9"}, {7, "9"}, {8, ""},
			} {
				skyhook.RemoveNodePriority(names[step.remove])
				Expect(skyhook.Status.NodeOrderFinished).To(Equal(step.finished), "after %d", step.remove)
			}
			Expect(skyhook.Status.NodeOrderOffset).To(Equal(10))
		})

		It("should keep every node's order through picks and removals saved to the apiserver", func() {
			random := rand.New(rand.NewSource(GinkgoRandomSeed()))
			skyhook := &Skyhook{NodeWright: &v1alpha1.NodeWright{}}
			expected := map[string]int{}
			next := 0
			now := time.Now()

			for step := range 500 {
				// Often the same second as the last step, sometimes earlier, as after a leader change.
				now = now.Add(time.Duration(random.Intn(1500)-300) * time.Millisecond)
				if random.Intn(4) == 0 {
					names := []string{}
					for _, i := range random.Perm(100)[:5] {
						name := fmt.Sprintf("node-%02d", i)
						if _, ok := expected[name]; !ok {
							names = append(names, name)
						}
					}
					skyhook.AddNodePriorities(names, metav1.NewTime(now))
					slices.Sort(names)
					for _, name := range names {
						expected[name] = next
						next++
					}
				} else if len(expected) > 0 {
					names := slices.Sorted(maps.Keys(expected))
					name := names[random.Intn(len(names))]
					skyhook.RemoveNodePriority(name)
					delete(expected, name)
				}

				raw, err := json.Marshal(skyhook.Status)
				Expect(err).ToNot(HaveOccurred())
				skyhook.Status = v1alpha1.NodeWrightStatus{}
				Expect(json.Unmarshal(raw, &skyhook.Status)).To(Succeed())

				Expect(skyhook.Status.NodePriority).To(HaveLen(len(expected)))
				for name, order := range expected {
					Expect(skyhook.NodeOrder(name)).To(Equal(order), "%s at step %d", name, step)
				}
				if len(expected) == 0 {
					Expect(skyhook.Status.NodeOrderFinished).To(BeEmpty())
				}
			}
		})

		It("should return 0 for node not in priority", func() {
			skyhook := &Skyhook{
				NodeWright: &v1alpha1.NodeWright{
					Status: v1alpha1.NodeWrightStatus{
						NodeOrderOffset: 5,
						NodePriority: map[string]metav1.Time{
							"node-1": metav1.Now(),
						},
					},
				},
			}

			Expect(skyhook.NodeOrder("node-missing")).To(Equal(0))
		})

		It("should return 0 for nil map", func() {
			skyhook := &Skyhook{
				NodeWright: &v1alpha1.NodeWright{},
			}

			Expect(skyhook.NodeOrder("node-1")).To(Equal(0))
		})
	})

	Context("AddCondition", func() {
		It("should be a no-op when re-asserting an unchanged condition with a fresh LastTransitionTime", func() {
			// Regression test: callers pass metav1.Now() for LastTransitionTime on
			// every refresh. Without preserving the existing time when Status is
			// unchanged, AddCondition would set Updated=true on every reconcile,
			// which causes ReportState to short-circuit and prevents the rest of
			// Reconcile from running (see uninstall-fix-config chainsaw test).
			existing := metav1.Condition{
				Type:               "TypeA",
				Status:             metav1.ConditionTrue,
				Reason:             "Reason",
				Message:            "msg",
				ObservedGeneration: 1,
				LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour)),
			}
			skyhook := &Skyhook{
				NodeWright: &v1alpha1.NodeWright{
					Status: v1alpha1.NodeWrightStatus{
						Conditions: []metav1.Condition{existing},
					},
				},
			}

			skyhook.AddCondition(metav1.Condition{
				Type:               "TypeA",
				Status:             metav1.ConditionTrue,
				Reason:             "Reason",
				Message:            "msg",
				ObservedGeneration: 1,
				LastTransitionTime: metav1.Now(),
			})

			Expect(skyhook.Updated).To(BeFalse())
			Expect(skyhook.Status.Conditions).To(HaveLen(1))
			Expect(skyhook.Status.Conditions[0].LastTransitionTime).To(Equal(existing.LastTransitionTime))
		})

		It("should set Updated and bump LastTransitionTime when Status changes", func() {
			old := metav1.NewTime(time.Now().Add(-time.Hour))
			skyhook := &Skyhook{
				NodeWright: &v1alpha1.NodeWright{
					Status: v1alpha1.NodeWrightStatus{
						Conditions: []metav1.Condition{
							{Type: "TypeA", Status: metav1.ConditionFalse, Reason: "R", LastTransitionTime: old},
						},
					},
				},
			}

			fresh := metav1.Now()
			skyhook.AddCondition(metav1.Condition{
				Type:               "TypeA",
				Status:             metav1.ConditionTrue,
				Reason:             "R",
				LastTransitionTime: fresh,
			})

			Expect(skyhook.Updated).To(BeTrue())
			Expect(skyhook.Status.Conditions[0].Status).To(Equal(metav1.ConditionTrue))
			Expect(skyhook.Status.Conditions[0].LastTransitionTime).To(Equal(fresh))
		})

		It("should set Updated when ObservedGeneration changes even if Status matches", func() {
			old := metav1.NewTime(time.Now().Add(-time.Hour))
			skyhook := &Skyhook{
				NodeWright: &v1alpha1.NodeWright{
					Status: v1alpha1.NodeWrightStatus{
						Conditions: []metav1.Condition{
							{Type: "TypeA", Status: metav1.ConditionTrue, Reason: "R", ObservedGeneration: 1, LastTransitionTime: old},
						},
					},
				},
			}

			skyhook.AddCondition(metav1.Condition{
				Type:               "TypeA",
				Status:             metav1.ConditionTrue,
				Reason:             "R",
				ObservedGeneration: 2,
				LastTransitionTime: metav1.Now(),
			})

			Expect(skyhook.Updated).To(BeTrue())
			Expect(skyhook.Status.Conditions[0].ObservedGeneration).To(Equal(int64(2)))
			// Status didn't transition — preserve original LastTransitionTime.
			Expect(skyhook.Status.Conditions[0].LastTransitionTime).To(Equal(old))
		})

		It("should append a new condition when not present", func() {
			skyhook := &Skyhook{NodeWright: &v1alpha1.NodeWright{}}

			skyhook.AddCondition(metav1.Condition{
				Type:   "TypeA",
				Status: metav1.ConditionTrue,
				Reason: "R",
			})

			Expect(skyhook.Updated).To(BeTrue())
			Expect(skyhook.Status.Conditions).To(HaveLen(1))
		})
	})

	Context("RemoveCondition", func() {
		It("should remove a condition by type", func() {
			skyhook := &Skyhook{
				NodeWright: &v1alpha1.NodeWright{
					Status: v1alpha1.NodeWrightStatus{
						Conditions: []metav1.Condition{
							{Type: "TypeA", Status: metav1.ConditionTrue, Reason: "A"},
							{Type: "TypeB", Status: metav1.ConditionTrue, Reason: "B"},
						},
					},
				},
			}

			skyhook.RemoveCondition("TypeA")
			Expect(skyhook.Status.Conditions).To(HaveLen(1))
			Expect(skyhook.Status.Conditions[0].Type).To(Equal("TypeB"))
			Expect(skyhook.Updated).To(BeTrue())
		})

		It("should be a no-op when condition does not exist", func() {
			skyhook := &Skyhook{
				NodeWright: &v1alpha1.NodeWright{
					Status: v1alpha1.NodeWrightStatus{
						Conditions: []metav1.Condition{
							{Type: "TypeA", Status: metav1.ConditionTrue, Reason: "A"},
						},
					},
				},
			}

			skyhook.RemoveCondition("TypeNonExistent")
			Expect(skyhook.Status.Conditions).To(HaveLen(1))
			Expect(skyhook.Updated).To(BeFalse())
		})
	})
})
