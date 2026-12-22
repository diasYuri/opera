package execution

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/diasYuri/y/pkg/agent"
	"github.com/diasYuri/y/pkg/tools"
)

const workArtifactsBucket = "work_artifacts"

type workArtifacts struct {
	Version string `json:"version"`
}

func (s *Service) captureWorkArtifacts(ctx context.Context, id string) (workArtifacts, error) {
	if s.AuditRead == nil {
		return workArtifacts{}, nil
	}
	ops, err := s.Store.Operations(ctx, id)
	if err != nil {
		return workArtifacts{}, err
	}
	childOps, err := s.Work.acceptedWorkEdits(ctx, id)
	if err != nil {
		return workArtifacts{}, err
	}
	paths := make(map[string]bool)
	for _, operation := range append(ops, childOps...) {
		for _, name := range workEditPaths(operation) {
			paths[name] = true
		}
	}
	if len(paths) == 0 {
		return workArtifacts{}, nil
	}
	names := make([]string, 0, len(paths))
	for name := range paths {
		names = append(names, name)
	}
	slices.Sort(names)
	digests := make([]string, 0, 2*len(names))
	allReadable := true
	for _, name := range names {
		chunk, err := s.AuditRead(ctx, s.Workspace, name, 0, 1)
		if ctx.Err() != nil {
			return workArtifacts{}, ctx.Err()
		}
		if err != nil {
			allReadable = false
			break
		}
		digests = append(digests, name, chunk.Digest)
	}
	if !allReadable {
		return workArtifacts{}, nil
	}
	raw, _ := json.Marshal(digests)
	return workArtifacts{Version: fmt.Sprintf("%x", sha256.Sum256(raw))}, nil
}

func (s *Service) refreshWorkArtifacts(ctx context.Context, id string) (workArtifacts, error) {
	value, err := s.captureWorkArtifacts(ctx, id)
	if err != nil {
		return value, err
	}
	return value, s.Records.Put(ctx, workArtifactsBucket, id, value)
}

func (s *Service) workArtifacts(ctx context.Context, id string) (workArtifacts, error) {
	doc, err := s.Records.Get(ctx, workArtifactsBucket, id)
	if errors.Is(err, sql.ErrNoRows) {
		return workArtifacts{}, nil
	}
	if err != nil {
		return workArtifacts{}, err
	}
	var artifact workArtifacts
	err = json.Unmarshal(doc.Data, &artifact)
	return artifact, err
}

func workCheckArtifacts(response tools.ToolResponse, before, after workArtifacts) tools.ToolResponse {
	if before.Version == "" || before != after {
		return response
	}
	fields := map[string]json.RawMessage{}
	if len(response.Metadata) != 0 && json.Unmarshal(response.Metadata, &fields) != nil {
		return response
	}
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	fields["work_artifacts_version"], _ = json.Marshal(after.Version)
	response.Metadata, _ = json.Marshal(fields)
	return response
}

func checkObservedArtifacts(operation agent.OperationRecord, current workArtifacts) bool {
	if operation.Response == nil || current.Version == "" {
		return false
	}
	var observed struct {
		Version string `json:"work_artifacts_version"`
	}
	return json.Unmarshal(operation.Response.Metadata, &observed) == nil && observed.Version == current.Version
}
