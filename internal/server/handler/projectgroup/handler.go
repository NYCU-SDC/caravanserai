// Package projectgroup serves POST/GET /api/v1/projectgroups and
// GET/PUT/DELETE /api/v1/projectgroups/{name} for shared Project policy.
package projectgroup

import (
	"encoding/json"
	"net/http"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/store"

	handlerutil "github.com/NYCU-SDC/summer/pkg/handler"
	logutil "github.com/NYCU-SDC/summer/pkg/log"
	"github.com/NYCU-SDC/summer/pkg/middleware"
	"github.com/NYCU-SDC/summer/pkg/problem"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

// Handler serves policy CRUD; no admission or workload mutation happens here.
type Handler struct {
	logger        *zap.Logger
	store         store.ProjectGroupStore
	tracer        trace.Tracer
	problemWriter *problem.HttpWriter
}

func NewHandler(logger *zap.Logger, s store.ProjectGroupStore, pw *problem.HttpWriter) *Handler {
	return &Handler{logger: logger, store: s, tracer: otel.Tracer("projectgroup/handler"), problemWriter: pw}
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux, mid *middleware.Set) {
	for _, route := range []string{
		"POST /api/v1/projectgroups", "GET /api/v1/projectgroups",
		"GET /api/v1/projectgroups/{name}", "PUT /api/v1/projectgroups/{name}",
		"DELETE /api/v1/projectgroups/{name}",
	} {
		mux.HandleFunc(route, mid.HandlerFunc(h.serve))
	}
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request) {
	ctx, span := h.tracer.Start(r.Context(), r.Method+" projectgroup")
	defer span.End()
	logger := logutil.WithContext(ctx, h.logger)
	var result any
	var err error
	status := http.StatusOK
	switch r.Method {
	case http.MethodPost, http.MethodPut:
		var group v1.ProjectGroup
		if decodeErr := json.NewDecoder(r.Body).Decode(&group); decodeErr != nil {
			err = handlerutil.NewValidationError("body", nil, "invalid request body: "+decodeErr.Error())
			break
		}
		name := r.PathValue("name")
		if r.Method == http.MethodPut {
			if group.Name != "" && group.Name != name {
				err = handlerutil.NewValidationError("metadata.name", group.Name, "metadata.name does not match URL path")
				break
			}
			group.Name = name
		}
		if validationErr := v1.ValidateName(group.Name); validationErr != nil {
			err = handlerutil.NewValidationError("metadata.name", group.Name, validationErr.Error())
			break
		}
		if validationErr := v1.ValidateNamespace(group.Namespace); validationErr != nil {
			err = handlerutil.NewValidationError("metadata.namespace", group.Namespace, validationErr.Error())
			break
		}
		if validationErr := v1.ValidateProjectGroupSpec(group.Spec); validationErr != nil {
			err = handlerutil.NewValidationError("spec", nil, validationErr.Error())
			break
		}
		group.TypeMeta = v1.TypeMeta{APIVersion: v1.APIVersion, Kind: "ProjectGroup"}
		group.Namespace = v1.DefaultNamespace
		if r.Method == http.MethodPost {
			err = h.store.CreateProjectGroup(ctx, &group)
			status = http.StatusCreated
		} else {
			err = h.store.UpdateProjectGroup(ctx, &group)
		}
		result = &group
	case http.MethodGet:
		if name := r.PathValue("name"); name != "" {
			result, err = h.store.GetProjectGroup(ctx, name)
		} else {
			var groups []*v1.ProjectGroup
			groups, err = h.store.ListProjectGroups(ctx)
			list := v1.ProjectGroupList{
				TypeMeta: v1.TypeMeta{APIVersion: v1.APIVersion, Kind: "ProjectGroupList"},
				Items:    make([]v1.ProjectGroup, len(groups)),
			}
			for i, group := range groups {
				list.Items[i] = *group
			}
			result = list
		}
	case http.MethodDelete:
		err = h.store.DeleteProjectGroup(ctx, r.PathValue("name"))
		status = http.StatusNoContent
	}
	if err != nil {
		h.problemWriter.WriteError(ctx, w, err, logger)
		return
	}
	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return
	}
	handlerutil.WriteJSONResponse(w, status, result)
}
