package models

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strings"
	"time"
)

const StaleAfter = 2 * time.Minute

func Digest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (d Deploy) OwnedBy(token string) bool {
	return token != "" && subtle.ConstantTimeCompare([]byte(Digest(token)), []byte(d.TokenDigest)) == 1
}

func (d Deploy) Restore() bool { return d.Kind == "restore" }

func (d Deploy) InFlight() bool { return d.Status == "in_flight" }

func (d Deploy) StatusWords() string { return strings.ReplaceAll(d.Status, "_", " ") }

var (
	DeploySteps  = []string{"Test", "Secrets", "Build", "Snapshot", "Accessories", "Release", "Deploy", Switched, "Post-deploy"}
	RestoreSteps = []string{"Prepare", "Image", "Accessories", "Restore data", "Safety snapshot", "Switch", Switched}
	CopySteps    = []string{"Test", "Secrets", "Build", "Snapshot", "Accessories", "Copy data", "Release", "Deploy", Switched, "Handover", "Post-deploy"}
)

func (d Deploy) Steps() []string {
	switch d.Kind {
	case "restore":
		return RestoreSteps
	case "copy":
		return CopySteps
	}
	return DeploySteps
}

type StepState struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

func (d Deploy) StepStates() []StepState {
	steps := d.Steps()
	out := make([]StepState, len(steps))
	at := -1
	for i, s := range steps {
		if s == d.Step {
			at = i
			break
		}
	}
	if at < 0 {
		at = 1
		if d.Runner != "" || d.Restore() {
			at = 0
		}
	}
	for i, name := range steps {
		state := "current"
		switch {
		case d.Status == "queued":
			state = "pending"
		case name == "Test" && d.Runner == "":
			state = "skipped"
		case d.Status == "go" || i < at:
			state = "done"
		case i > at:
			state = "pending"
		case d.Status == "no_go":
			state = "failed"
		}
		out[i] = StepState{Name: name, State: state}
	}
	return out
}
