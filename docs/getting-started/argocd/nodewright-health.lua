-- SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
-- SPDX-License-Identifier: Apache-2.0
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.
-- You may obtain a copy of the License at
--
-- http://www.apache.org/licenses/LICENSE-2.0
--
-- Unless required by applicable law or agreed to in writing, software
-- distributed under the License is distributed on an "AS IS" BASIS,
-- WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
-- See the License for the specific language governing permissions and
-- limitations under the License.

local status = type(obj.status) == "table" and obj.status or {}
local state = status.status
if state == "erroring" then
  return {status = "Degraded", message = "NodeWright is erroring"}
end
if state == "paused" or state == "disabled" then
  return {status = "Suspended", message = "NodeWright is " .. state}
end

local generation = type(obj.metadata) == "table" and obj.metadata.generation
if type(status.conditions) == "table" then
  for _, condition in ipairs(status.conditions) do
    if type(condition) == "table" and condition.type == "Ready" then
      if type(generation) ~= "number" or condition.observedGeneration ~= generation then
        return {status = "Progressing", message = "Waiting for Ready for the current generation"}
      end
      if condition.status == "True" then
        return {status = "Healthy", message = "Ready for the current generation"}
      end
      if type(condition.message) == "string" and condition.message ~= "" then
        return {status = "Progressing", message = condition.message}
      end
    end
  end
end

local message = "Waiting for NodeWright Ready condition"
if type(state) == "string" and state ~= "" then
  message = message .. " (" .. state .. ")"
end
return {status = "Progressing", message = message}
