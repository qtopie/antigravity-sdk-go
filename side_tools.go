// Copyright 2026 qtopie
// SPDX-License-Identifier: Apache-2.0
//
// Go port of the capability handling in the Google Antigravity Python SDK
// (Copyright 2026 Google LLC, Apache-2.0).

package antigravity

import (
	"math"

	"github.com/qtopie/antigravity-sdk-go/proto"
	googleproto "google.golang.org/protobuf/proto"
)

// buildHarnessSideTools translates a CapabilitiesConfig into the harness tool toggles.
func buildHarnessSideTools(c CapabilitiesConfig) *proto.HarnessSideTools {
	active := c.ActiveTools()
	on := func(t BuiltinTool) *bool { return googleproto.Bool(active[t]) }

	subagents := proto.SubagentsConfig_builder{
		Enabled:          googleproto.Bool(c.EnableSubagents && active[BuiltinToolInvokeSubagent]),
		AllowedSubagents: c.AllowedSubagents,
	}
	if c.MaxSubagentDepth != nil {
		subagents.MaxNestingDepth = googleproto.Int32(int32(*c.MaxSubagentDepth))
	}

	runCmd := proto.RunCommandToolConfig_builder{Enabled: on(BuiltinToolRunCommand)}
	if rc := c.RunCommand; rc != nil {
		runCmd.EnableDaemonCommands = googleproto.Bool(rc.EnableDaemons)
		runCmd.EnableSandbox = googleproto.Bool(rc.EnableSandbox)
		if rc.TimeoutSeconds != nil {
			runCmd.MaxTimeoutMs = googleproto.Uint32(uint32(math.Round(*rc.TimeoutSeconds * 1000)))
		}
	}

	return proto.HarnessSideTools_builder{
		Subagents:     subagents.Build(),
		RunWorkflow:   proto.RunWorkflowToolConfig_builder{Enabled: googleproto.Bool(c.EnableSubagents && active[BuiltinToolRunWorkflow])}.Build(),
		Find:          proto.FindToolConfig_builder{Enabled: on(BuiltinToolFindFile)}.Build(),
		UserQuestions: proto.UserQuestionsConfig_builder{Enabled: on(BuiltinToolAskQuestion)}.Build(),
		RunCommand:    runCmd.Build(),
		ManageTask: proto.ManageTaskToolConfig_builder{
			Enabled: googleproto.Bool(active[BuiltinToolRunCommand] || active[BuiltinToolSchedule]),
		}.Build(),
		Schedule:       proto.ScheduleToolConfig_builder{Enabled: on(BuiltinToolSchedule)}.Build(),
		FileEdit:       proto.FileEditToolConfig_builder{Enabled: on(BuiltinToolEditFile)}.Build(),
		ViewFile:       proto.ViewFileToolConfig_builder{Enabled: on(BuiltinToolViewFile)}.Build(),
		WriteToFile:    proto.WriteToFileToolConfig_builder{Enabled: on(BuiltinToolCreateFile)}.Build(),
		GrepSearch:     proto.GrepSearchToolConfig_builder{Enabled: on(BuiltinToolSearchDir)}.Build(),
		ListDir:        proto.ListDirToolConfig_builder{Enabled: on(BuiltinToolListDir)}.Build(),
		GenerateImage:  proto.GenerateImageToolConfig_builder{Enabled: on(BuiltinToolGenerateImage)}.Build(),
		SearchWeb:      proto.SearchWebToolConfig_builder{Enabled: on(BuiltinToolSearchWeb)}.Build(),
		ReadUrlContent: proto.ReadUrlContentToolConfig_builder{Enabled: on(BuiltinToolReadURLContent)}.Build(),
	}.Build()
}
