// Package engine syncs two folders over a connection. The side that was asked to
// sync drives; the other side serves its requests.
package engine

import (
	"os"

	"github.com/TheSorry404/synonym/internal/ignore"
	"github.com/TheSorry404/synonym/internal/merge"
	"github.com/TheSorry404/synonym/internal/object"
	"github.com/TheSorry404/synonym/internal/replica"
	"github.com/TheSorry404/synonym/internal/scan"
	"github.com/TheSorry404/synonym/internal/tasks"
)

// Version is the release, set at build time.
var Version = "dev"

type openParams struct {
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
	Name     string `json:"name"` // of the asking machine
	ID       string `json:"id"`   // of the asking side's folder
	Path     string `json:"path"`
	Create   bool   `json:"create"`
}

// Remote describes the other side.
type Remote struct {
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
	Name     string `json:"name"`
	OS       string `json:"os"`
	ID       string `json:"id"`
	Root     string `json:"root"`
	Windows  bool   `json:"windows"`
	Fold     bool   `json:"fold"`
	Created  bool   `json:"created"` // the folder did not exist before
	NoTasks  bool   `json:"noTasks"` // it does not let us run syn.yml
	// Names is what lies at the top of the folder, or part of it if that is a lot.
	Names []string `json:"names"`
}

type claimParams struct {
	ID   string `json:"id"`
	Name string `json:"name"` // of the asking machine
}

type claimReply struct {
	Folder string `json:"folder"`
	Proof  []byte `json:"proof"`
}

type scanParams struct {
	Known object.Hash       `json:"known"` // a tree the asker has
	Rules []ignore.DirRules `json:"rules,omitempty"`
}

type scanReply struct {
	Tree    object.Hash       `json:"tree"`
	Base    object.Hash       `json:"base"`
	Skipped []scan.Skipped    `json:"skipped"`
	Rules   []ignore.DirRules `json:"rules"`
}

type treesParams struct {
	Root  object.Hash `json:"root"`
	Known object.Hash `json:"known"`
}

type hashes struct {
	Hashes []object.Hash `json:"hashes"`
}

type applyParams struct {
	Changes []merge.Change `json:"changes"`
}

type applyReply struct {
	Failed []replica.Failure `json:"failed"`
	Tree   object.Hash       `json:"tree"`
}

type commitParams struct {
	Base   object.Hash `json:"base"`
	ID     string      `json:"id"`
	Kind   string      `json:"kind"`
	Undoes string      `json:"undoes,omitempty"`
	In     int         `json:"in"`
	Out    int         `json:"out"`
}

type revertParams struct {
	ID string `json:"id"`
}

type revertReply struct {
	Reverted []string          `json:"reverted"`
	Kept     []string          `json:"kept"`
	Failed   []replica.Failure `json:"failed"`
}

type runParams struct {
	Changed []string `json:"changed"`
	Only    []string `json:"only,omitempty"`
	All     bool     `json:"all,omitempty"`
	Force   bool     `json:"force,omitempty"`
}

// RunReply is the outcome of running tasks on the other side.
type RunReply struct {
	Results  []tasks.Result `json:"results"`
	Rollback bool           `json:"rollback"` // syn.yml asks for a rollback on failure
	// Made lists files the tasks created or changed inside the folder.
	Made []string `json:"made,omitempty"`
}

type logsParams struct {
	Name   string `json:"name"`
	Lines  int    `json:"lines"`
	Follow bool   `json:"follow"`
}

type names struct {
	Names []string `json:"names"`
}

type infos struct {
	Tasks []tasks.Info `json:"tasks"`
}

type nothing struct{}

// Meter reports progress of a long operation.
type Meter struct {
	Stage string `json:"stage"`
	Files int    `json:"files,omitempty"`
	Bytes int64  `json:"bytes,omitempty"`
	Total int64  `json:"total,omitempty"`
}

// Codes of errors the asking side reacts to.
const (
	codeProtocol = "protocol"
	codeRefused  = "refused"
)

// MachineName is what this machine calls itself.
func MachineName() string {
	if name := os.Getenv("SYNONYM_NAME"); name != "" {
		return name
	}
	name, err := os.Hostname()
	if err != nil || name == "" {
		return "unknown"
	}
	return name
}
