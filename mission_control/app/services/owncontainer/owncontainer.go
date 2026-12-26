package owncontainer

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/scttymn/houston/mission_control/app/services/dockercmd"
)

const (
	ConfigFiles = "com.docker.compose.project.config_files"
	WorkingDir  = "com.docker.compose.project.working_dir"
)

type Own struct {
	Docker   dockercmd.Runner
	Hostname string
}

func (o Own) Labels(ctx context.Context) map[string]string {
	ran := o.Docker.Run(ctx, []string{"inspect", "--format", "{{json .Config.Labels}}", o.Hostname}, dockercmd.Opts{Timeout: 5 * time.Second})
	labels := map[string]string{}
	if ran.OK {
		json.Unmarshal([]byte(ran.Output), &labels)
	}
	return labels
}

func (o Own) ComposeFile(ctx context.Context) (file, dir string) {
	labels := o.Labels(ctx)
	file, _, _ = strings.Cut(labels[ConfigFiles], ",")
	return file, labels[WorkingDir]
}

func (o Own) PortAddress(ctx context.Context) string {
	ran := o.Docker.Run(ctx, []string{"inspect", "--format", "{{json .HostConfig.PortBindings}}", o.Hostname}, dockercmd.Opts{Timeout: 5 * time.Second})
	if !ran.OK {
		return ""
	}
	var bindings map[string][]struct {
		HostIP string `json:"HostIp"`
	}
	if json.Unmarshal([]byte(ran.Output), &bindings) != nil {
		return ""
	}
	for _, list := range bindings {
		for _, b := range list {
			switch b.HostIP {
			case "", "0.0.0.0", "::":
				return "0.0.0.0"
			}
			return b.HostIP
		}
	}
	return ""
}
