package mcpregistry

import (
	"maps"

	"github.com/holon-sh/protocol"
)

func BuildRecord(app protocol.App, descriptor *Descriptor) protocol.BuildRecord {
	record := protocol.BuildRecord{SchemaVersion: 1, AppName: app.Name, Runtime: app.BuildRuntime, UnsupportedReasons: []string{}}
	record.Runtime.Env = map[string]protocol.Input{}
	maps.Copy(record.Runtime.Env, app.Env)
	if app.OAuth != nil {
		record.UnsupportedReasons = append(record.UnsupportedReasons, "This build requires deployment OAuth configuration; deploy it with the CLI.")
	}
	if descriptor != nil {
		record.ServerName, record.ServerVersion = descriptor.Name, descriptor.Version
		record.Title, record.Description = descriptor.Title, descriptor.Description
	}

	return record
}
