package v1

import (
	"fmt"
	"time"
)

// PrepareProjectDeletion decides normal deletion from the locked Project state.
// Only a provably never-assigned Project may disappear immediately. Every other
// live Project retains its assignment and cleanup obligations for the Agent.
func PrepareProjectDeletion(project *Project, writer PhaseWriter, at time.Time) (bool, error) {
	if writer != WriterDeleteAPI && writer != WriterGC {
		return false, fmt.Errorf("writer %s cannot request deletion", writer)
	}
	status := &project.Status
	if status.Phase == ProjectPhaseTerminating || status.Phase == ProjectPhaseTerminated {
		return false, nil
	}
	if ImmediateDeletionBlocker(project) == "" {
		return true, nil
	}
	if !PhaseTransitionAllowed(writer, status.Phase, ProjectPhaseTerminating) {
		return false, fmt.Errorf("project %q is %s; its deletion cannot start", project.Name, status.Phase)
	}
	status.Phase = ProjectPhaseTerminating
	if status.NodeRef != "" {
		status.EnsureRecovery().AddObligation(AssignmentIdentity{ProjectUID: project.UID, NodeName: status.NodeRef, AssignmentGeneration: status.AssignmentGeneration}, at.UTC(), ReleaseByDeletion)
	}
	reason, message := "DeletionRequested", "Deletion requested by API"
	if writer == WriterGC {
		reason, message = "Expired", "Project expiration reached"
	}
	status.Conditions = UpsertCondition(status.Conditions, Condition{Type: ConditionTypePhase, Status: ConditionTrue, Reason: reason, Message: message, LastTransitionTime: at.UTC()}, true)
	return false, nil
}
