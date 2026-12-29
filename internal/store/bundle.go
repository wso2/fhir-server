// Copyright (c) 2026, WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied. See the License for the
// specific language governing permissions and limitations
// under the License.

package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/wso2/fhir-server/internal/tenant"
)

// ─── Bundle request / response types ──────────────────────────────────────────

// BundleEntryRequest is one parsed entry of a transaction or batch Bundle.
type BundleEntryRequest struct {
	FullURL         string         // entry.fullUrl (e.g. "urn:uuid:…" or an absolute URL)
	Resource        map[string]any // entry.resource (nil for GET/DELETE)
	Method          string         // entry.request.method — GET, POST, PUT, PATCH, DELETE
	URL             string         // entry.request.url — "Patient", "Patient/123", "Patient?name=x"
	IfMatch         string         // entry.request.ifMatch — ETag, e.g. W/"2"
	IfNoneExist     string         // entry.request.ifNoneExist — conditional-create query
	IfNoneMatch     string         // entry.request.ifNoneMatch — conditional read
	IfModifiedSince string         // entry.request.ifModifiedSince — conditional read, an instant
}

// BundleEntryResult is the outcome of processing one entry. It maps to a
// transaction-response / batch-response Bundle entry.
type BundleEntryResult struct {
	Status   string         // HTTP status line, e.g. "201 Created"
	Location string         // entry.response.location (relative, e.g. "Patient/123/_history/1")
	ETag     string         // entry.response.etag, e.g. W/"1"
	Resource map[string]any // entry.resource for the response (POST/PUT/GET payloads)
	Outcome  map[string]any // OperationOutcome — set for batch entries that failed

	// Method/ResourceType/ID describe the interaction that produced this result.
	// They let the handler run post-commit maintenance (e.g. SearchParameter
	// registry sync/cleanup) uniformly, including for DELETE which has no Resource.
	Method       string
	ResourceType string
	ID           string
}

// BundleError is returned by ExecuteBundle when a transaction (atomic) Bundle
// fails. It carries the HTTP status the handler should surface and a diagnostic
// message; the whole transaction has already been rolled back.
type BundleError struct {
	HTTPStatus  int
	Code        string // FHIR issue code, e.g. "processing", "not-found"
	EntryIndex  int    // 0-based index of the offending entry, or -1
	Diagnostics string

	cause error // unexpected error behind a 500; logged, not returned to the client
}

// internalErrorDiagnostics is the diagnostics text returned for unexpected
// errors; the error itself is written to the server log.
const internalErrorDiagnostics = "internal server error; see server logs"

// internalBundleError returns a 500 BundleError with generic diagnostics. err
// is logged once the entry's final index is known (see logCause).
func internalBundleError(entryIndex int, err error) *BundleError {
	return &BundleError{HTTPStatus: 500, Code: "exception", EntryIndex: entryIndex, Diagnostics: internalErrorDiagnostics, cause: err}
}

// logCause logs the error behind an internal BundleError, if there is one.
func (e *BundleError) logCause(entryIndex int) {
	if e.cause != nil {
		slog.Error("bundle processing failed", "entry", entryIndex, "err", e.cause)
	}
}

func (e *BundleError) Error() string {
	if e.EntryIndex >= 0 {
		return fmt.Sprintf("bundle entry %d: %s", e.EntryIndex, e.Diagnostics)
	}
	return e.Diagnostics
}

// bundleOp is the planned, reference-resolved form of a BundleEntryRequest,
// ready for ordered execution.
type bundleOp struct {
	origIndex    int
	method       string
	resourceType string
	id           string // resolved target id (PUT/PATCH/DELETE/GET-read)
	versionID    string // for GET vread (_history/{vid})
	body         map[string]any
	ifMatch      int        // parsed If-Match version, or -1 for none
	query        url.Values // GET search / conditional delete filter
	isSearch     bool       // GET against a type (search) vs GET of an instance (read)

	// conditional-create / -update that matched an existing resource: no write
	// is performed and the entry resolves to the matched resource.
	skip        bool
	skipStatus  string
	skipResType string
	skipID      string

	// condQuery is set for a conditional create (If-None-Exist) or a conditional
	// update (PUT with a search and no id). It is resolved under the write
	// transaction's advisory lock, not while planning, so the match and the
	// insert cannot land on different connections.
	condQuery  string
	condCreate bool // If-None-Exist; false with condQuery set means conditional update
	fullURL    string
}

// ─── Entry point ──────────────────────────────────────────────────────────────

// ExecuteBundle processes a transaction or batch Bundle.
//
//   - "transaction": all entries are applied atomically in a single DB
//     transaction. urn:uuid references between entries are resolved, entries are
//     processed in FHIR verb order (DELETE, POST, PUT/PATCH, GET), and any error
//     rolls the whole Bundle back and returns a *BundleError.
//   - "batch": each entry is applied independently in its own transaction; a
//     failing entry yields an OperationOutcome in its response and does not
//     affect the others. ExecuteBundle itself returns a nil error.
//
// baseURL is used to recognise references written as absolute URLs.
func (s *Store) ExecuteBundle(ctx context.Context, bundleType, baseURL string, entries []BundleEntryRequest) ([]BundleEntryResult, error) {
	switch bundleType {
	case "transaction":
		results, err := s.executeTransaction(ctx, baseURL, entries)
		var be *BundleError
		if errors.As(err, &be) {
			be.logCause(be.EntryIndex)
		}
		return results, err
	case "batch":
		return s.executeBatch(ctx, baseURL, entries), nil
	default:
		return nil, &BundleError{
			HTTPStatus:  400,
			Code:        "value",
			EntryIndex:  -1,
			Diagnostics: fmt.Sprintf("Bundle.type must be 'transaction' or 'batch', got %q", bundleType),
		}
	}
}

// ─── Transaction (atomic) ──────────────────────────────────────────────────────

func (s *Store) executeTransaction(ctx context.Context, baseURL string, entries []BundleEntryRequest) ([]BundleEntryResult, error) {
	// Plan: assign ids and record conditional queries. The match itself runs
	// inside the write transaction, under the advisory lock.
	ops, refMap, err := s.planOps(ctx, baseURL, entries)
	if err != nil {
		return nil, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, internalBundleError(-1, err)
	}
	defer tx.Rollback(ctx)

	if err := setTenantTx(ctx, tx); err != nil {
		return nil, internalBundleError(-1, err)
	}

	if err := s.resolveConditionals(ctx, tx, ops, refMap); err != nil {
		return nil, err
	}

	// Rewrite urn:uuid / absolute-URL references to "Type/id" form across every
	// resource body so inter-entry references point at the assigned ids.
	// Conditionals are already resolved, so a matched If-None-Exist rewrites
	// to the existing id rather than the tentative one.
	for i := range ops {
		if ops[i].body != nil {
			rewriteReferences(ops[i].body, refMap)
		}
	}

	// Process in FHIR verb order, preserving original order within each verb.
	order := verbOrder(ops)

	// A resource created by a POST can have its resources row buffered for a
	// batched COPY only if no later entry reads it back within this transaction
	// (an instance GET, or a PUT/PATCH/DELETE targeting the same id). readSet
	// collects those read/mutate targets so a created row that something observes
	// is written immediately instead.
	readSet := make(map[string]bool)
	for i := range ops {
		o := ops[i]
		if o.skip || o.id == "" {
			continue
		}
		switch o.method {
		case "GET", "PUT", "PATCH", "DELETE":
			readSet[o.resourceType+"/"+o.id] = true
		}
	}

	w := s.newBundleWriter(ctx)
	results := make([]BundleEntryResult, len(ops))
	for _, idx := range order {
		op := ops[idx]
		deferResource := op.method == "POST" && op.id != "" && !readSet[op.resourceType+"/"+op.id]
		res, berr := s.execOpInTx(ctx, tx, op, w, deferResource)
		if berr != nil {
			berr.EntryIndex = op.origIndex
			return nil, berr // defer rolls the whole transaction back
		}
		results[op.origIndex] = res
	}

	// Flush the whole bundle's buffered index, resources, and history writes as a
	// handful of batched INSERT / DELETE statements before COMMIT. A row-limit
	// overflow surfaces here as a 413 (WriteLimitError → storeErrToBundleErr).
	if err := s.flushAndVerify(ctx, tx, w); err != nil {
		be := storeErrToBundleErr(err)
		be.EntryIndex = -1
		return nil, be
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, internalBundleError(-1, err)
	}

	slog.Debug("processed transaction bundle", "entries", len(entries))
	return results, nil
}

// execOpInTx runs a single planned op against an open transaction, stamping the
// result with the interaction's method/type/id so the caller can run post-commit
// maintenance (e.g. SearchParameter registry sync) uniformly. A returned
// *BundleError aborts (and rolls back) the whole transaction.
func (s *Store) execOpInTx(ctx context.Context, tx pgx.Tx, op bundleOp, w *bundleWriter, deferResource bool) (BundleEntryResult, *BundleError) {
	res, berr := s.runOpInTx(ctx, tx, op, w, deferResource)
	if berr != nil {
		return res, berr
	}
	res.Method = op.method
	if op.skip && op.skipResType != "" {
		res.ResourceType = op.skipResType
		res.ID = op.skipID
	} else {
		res.ResourceType = op.resourceType
		if res.ID == "" {
			res.ID = op.id
		}
	}
	return res, nil
}

// runOpInTx executes a single planned op against the open transaction. Index,
// history, and (when deferResource is set) resources writes are buffered into w
// for the bundle-level batched flush.
func (s *Store) runOpInTx(ctx context.Context, tx pgx.Tx, op bundleOp, w *bundleWriter, deferResource bool) (BundleEntryResult, *BundleError) {
	if op.skip {
		return BundleEntryResult{
			Status:   op.skipStatus,
			Location: op.skipResType + "/" + op.skipID,
		}, nil
	}

	switch op.method {
	case "POST":
		res, err := s.createInTx(ctx, tx, op.resourceType, op.body, w, deferResource)
		if err != nil {
			return BundleEntryResult{}, storeErrToBundleErr(err)
		}
		id, _ := res["id"].(string)
		return BundleEntryResult{
			Status:   "201 Created",
			Location: fmt.Sprintf("%s/%s/_history/%s", op.resourceType, id, metaVersionID(res)),
			ETag:     etag(res),
			Resource: res,
		}, nil

	case "PUT":
		res, err := s.updateInTx(ctx, tx, op.resourceType, op.id, op.body, op.ifMatch, w)
		if err != nil {
			// A missing target creates the resource at the requested id (FHIR
			// "update as create"): a conditional update that matched zero
			// resources, or a plain PUT to a new id. A PUT with an If-Match
			// precondition never creates — the version check against a missing
			// resource stays a 404, which rolls the transaction back.
			if _, ok := err.(NotFoundError); ok && op.ifMatch < 0 {
				op.body["id"] = op.id
				// Write this created row immediately (deferResource=false): the
				// conditional target id may be referenced by a later entry.
				cres, cerr := s.createInTx(ctx, tx, op.resourceType, op.body, w, false)
				if cerr != nil {
					return BundleEntryResult{}, storeErrToBundleErr(cerr)
				}
				cid, _ := cres["id"].(string)
				return BundleEntryResult{
					Status:   "201 Created",
					Location: fmt.Sprintf("%s/%s/_history/%s", op.resourceType, cid, metaVersionID(cres)),
					ETag:     etag(cres),
					Resource: cres,
				}, nil
			}
			return BundleEntryResult{}, storeErrToBundleErr(err)
		}
		id, _ := res["id"].(string)
		return BundleEntryResult{
			Status:   "200 OK",
			Location: fmt.Sprintf("%s/%s/_history/%s", op.resourceType, id, metaVersionID(res)),
			ETag:     etag(res),
			Resource: res,
		}, nil

	case "PATCH":
		res, _, err := s.patchInTx(ctx, tx, op.resourceType, op.id, op.body, w)
		if err != nil {
			return BundleEntryResult{}, storeErrToBundleErr(err)
		}
		id, _ := res["id"].(string)
		return BundleEntryResult{
			Status:   "200 OK",
			Location: fmt.Sprintf("%s/%s/_history/%s", op.resourceType, id, metaVersionID(res)),
			ETag:     etag(res),
			Resource: res,
		}, nil

	case "DELETE":
		if err := s.deleteInTx(ctx, tx, op.resourceType, op.id, w); err != nil {
			if _, ok := err.(NotFoundError); ok {
				// Deleting something that does not exist is a no-op success.
				return BundleEntryResult{Status: "204 No Content"}, nil
			}
			return BundleEntryResult{}, storeErrToBundleErr(err)
		}
		return BundleEntryResult{Status: "204 No Content"}, nil

	case "GET":
		return s.execGetInTx(ctx, tx, op)

	default:
		return BundleEntryResult{}, &BundleError{
			HTTPStatus: 405, Code: "not-supported",
			Diagnostics: fmt.Sprintf("unsupported Bundle request method %q", op.method),
		}
	}
}

func (s *Store) execGetInTx(ctx context.Context, tx pgx.Tx, op bundleOp) (BundleEntryResult, *BundleError) {
	// Instance read (optionally a specific version) is served from the open
	// transaction so it reflects earlier entries in the same Bundle.
	if !op.isSearch {
		if op.versionID != "" {
			vid, _ := strconv.Atoi(op.versionID)
			res, err := s.GetVersion(ctx, op.resourceType, op.id, vid)
			if err != nil {
				return BundleEntryResult{}, storeErrToBundleErr(err)
			}
			return BundleEntryResult{Status: "200 OK", Resource: res, ETag: etag(res)}, nil
		}
		res, err := s.readInTx(ctx, tx, op.resourceType, op.id)
		if err != nil {
			return BundleEntryResult{}, storeErrToBundleErr(err)
		}
		return BundleEntryResult{Status: "200 OK", Resource: res, ETag: etag(res)}, nil
	}

	// Search is served from the committed snapshot (the pool), NOT the open
	// transaction — so a GET search at the end of a Bundle does not observe
	// not-yet-committed writes from earlier POST/PUT/PATCH/DELETE entries.
	// This is a known limitation of the current Store API: search uses the
	// pool, not a tx. Moving to a tx-aware search builder requires plumbing
	// pgx.Tx through buildExistsForValue, count(), fetch(), and resolveIncludes
	// — tracked as a follow-up so this PR doesn't grow into a Store refactor.
	// GETs are still processed last (FHIR verb order) so this only affects
	// Bundles that mix writes and reads against the same data.
	result, err := s.Search(ctx, SearchParams{ResourceType: op.resourceType, Params: valuesToMap(op.query)})
	if err != nil {
		return BundleEntryResult{}, storeErrToBundleErr(err)
	}
	return BundleEntryResult{Status: "200 OK", Resource: searchsetBundle(result)}, nil
}

// ─── Batch (independent entries) ───────────────────────────────────────────────

func (s *Store) executeBatch(ctx context.Context, baseURL string, entries []BundleEntryRequest) []BundleEntryResult {
	results := make([]BundleEntryResult, len(entries))
	for i, e := range entries {
		ops, refMap, err := s.planOps(ctx, baseURL, []BundleEntryRequest{e})
		if err != nil {
			results[i] = batchFailure(i, err)
			continue
		}

		tx, txerr := s.pool.Begin(ctx)
		if txerr != nil {
			results[i] = batchFailure(i, internalBundleError(i, txerr))
			continue
		}
		if txerr := setTenantTx(ctx, tx); txerr != nil {
			tx.Rollback(ctx)
			results[i] = batchFailure(i, internalBundleError(i, txerr))
			continue
		}
		if rerr := s.resolveConditionals(ctx, tx, ops, refMap); rerr != nil {
			tx.Rollback(ctx)
			results[i] = batchFailure(i, rerr)
			continue
		}
		op := ops[0]
		op.origIndex = 0
		// Each batch entry is its own transaction, so it uses its own writer and,
		// like a single create, writes any resources row immediately.
		w := s.newBundleWriter(ctx)
		res, berr := s.execOpInTx(ctx, tx, op, w, false)
		if berr != nil {
			tx.Rollback(ctx)
			results[i] = batchFailure(i, berr)
			continue
		}
		if ferr := s.flushAndVerify(ctx, tx, w); ferr != nil {
			tx.Rollback(ctx)
			results[i] = batchFailure(i, storeErrToBundleErr(ferr))
			continue
		}
		if cerr := tx.Commit(ctx); cerr != nil {
			results[i] = batchFailure(i, internalBundleError(i, cerr))
			continue
		}
		results[i] = res
	}
	slog.Debug("processed batch bundle", "entries", len(entries))
	return results
}

func batchFailure(entryIndex int, err error) BundleEntryResult {
	be, ok := err.(*BundleError)
	if !ok {
		be = internalBundleError(entryIndex, err)
	}
	be.logCause(entryIndex)
	return BundleEntryResult{
		Status:  fmt.Sprintf("%d %s", be.HTTPStatus, httpReason(be.HTTPStatus)),
		Outcome: operationOutcomeMap("error", be.Code, be.Diagnostics),
	}
}

// ─── Planning: id assignment, conditional resolution, reference map ────────────

func (s *Store) planOps(ctx context.Context, baseURL string, entries []BundleEntryRequest) ([]bundleOp, map[string]string, error) {
	ops := make([]bundleOp, len(entries))
	refMap := map[string]string{}

	for i, e := range entries {
		method := strings.ToUpper(strings.TrimSpace(e.Method))
		if method == "" {
			return nil, nil, &BundleError{HTTPStatus: 400, Code: "required", EntryIndex: i, Diagnostics: "entry.request.method is required"}
		}
		rt, id, vid, query, perr := parseEntryURL(baseURL, e.URL)
		if perr != "" {
			return nil, nil, &BundleError{HTTPStatus: 400, Code: "value", EntryIndex: i, Diagnostics: perr}
		}

		op := bundleOp{origIndex: i, method: method, resourceType: rt, id: id, versionID: vid, body: e.Resource, ifMatch: -1, fullURL: e.FullURL}

		if e.IfMatch != "" {
			if v, ok := parseETagVersion(e.IfMatch); ok {
				op.ifMatch = v
			} else {
				return nil, nil, &BundleError{HTTPStatus: 400, Code: "value", EntryIndex: i, Diagnostics: "invalid If-Match in entry.request.ifMatch"}
			}
		}

		switch method {
		case "POST":
			if rt == "" {
				return nil, nil, &BundleError{HTTPStatus: 400, Code: "value", EntryIndex: i, Diagnostics: "POST entry.request.url must be a resource type"}
			}
			if e.Resource == nil {
				return nil, nil, &BundleError{HTTPStatus: 400, Code: "required", EntryIndex: i, Diagnostics: "POST entry.resource is required"}
			}
			// Conditional create (If-None-Exist). The match runs later, in the write
			// transaction, after the advisory lock. A body resourceType check for
			// that path is deferred too: a match returns the existing resource
			// and never looks at the submitted type.
			if e.IfNoneExist != "" {
				query, qerr := IfNoneExistQuery(e.IfNoneExist)
				if qerr != nil {
					return nil, nil, &BundleError{HTTPStatus: 400, Code: "invalid", EntryIndex: i, Diagnostics: qerr.Error()}
				}
				op.condQuery = query
				op.condCreate = true
			}
			// Assign an id up front so other entries can reference this one.
			// A later match replaces it in the reference map.
			newID := assignedID(e.Resource)
			op.id = newID
			if op.body == nil {
				op.body = map[string]any{}
			}
			if !op.condCreate {
				if existingRT, ok := op.body["resourceType"].(string); ok && existingRT != "" && existingRT != rt {
					return nil, nil, &BundleError{HTTPStatus: 422, Code: "invalid", EntryIndex: i,
						Diagnostics: fmt.Sprintf("body resourceType %q does not match request.url resource type %q", existingRT, rt)}
				}
				op.body["resourceType"] = rt
				op.body["id"] = newID
			}
			if e.FullURL != "" {
				refMap[e.FullURL] = rt + "/" + newID
			}

		case "PUT":
			if rt == "" {
				return nil, nil, &BundleError{HTTPStatus: 400, Code: "value", EntryIndex: i, Diagnostics: "PUT entry.request.url must include a resource type"}
			}
			if e.Resource == nil {
				return nil, nil, &BundleError{HTTPStatus: 400, Code: "required", EntryIndex: i, Diagnostics: "PUT entry.resource is required"}
			}
			// Conditional update: url carries a query and no id. The match runs in
			// the write transaction under the same advisory lock as conditional
			// create, so two update-as-creates cannot both insert.
			if id == "" && len(query) > 0 {
				op.condQuery = query.Encode()
				op.id = assignedID(e.Resource) // tentative; replaced when a row matches
			}
			if op.id == "" {
				return nil, nil, &BundleError{HTTPStatus: 400, Code: "value", EntryIndex: i, Diagnostics: "PUT entry.request.url must include an id or a conditional query"}
			}
			if e.FullURL != "" {
				refMap[e.FullURL] = rt + "/" + op.id
			}

		case "PATCH", "DELETE":
			if method == "PATCH" && e.Resource == nil {
				return nil, nil, &BundleError{HTTPStatus: 400, Code: "required", EntryIndex: i, Diagnostics: "PATCH entry.resource is required"}
			}
			// Conditional delete: url carries a query and no id.
			if id == "" && len(query) > 0 {
				existingID, count, serr := s.conditionalMatch(ctx, rt, query.Encode())
				if serr != nil {
					return nil, nil, internalBundleError(i, serr)
				}
				if count == 0 {
					op.skip = true
					op.skipStatus = "204 No Content"
					ops[i] = op
					continue
				}
				if count > 1 {
					return nil, nil, &BundleError{HTTPStatus: 412, Code: "conflict", EntryIndex: i, Diagnostics: fmt.Sprintf("conditional %s matched %d resources", method, count)}
				}
				op.id = existingID
			}
			if op.id == "" {
				return nil, nil, &BundleError{HTTPStatus: 400, Code: "value", EntryIndex: i, Diagnostics: method + " entry.request.url must include an id or a conditional query"}
			}

		case "GET":
			if rt == "" {
				return nil, nil, &BundleError{HTTPStatus: 400, Code: "value", EntryIndex: i, Diagnostics: "GET entry.request.url must include a resource type"}
			}
			op.isSearch = id == ""
			op.query = query
		}

		ops[i] = op
	}

	return ops, refMap, nil
}

// resolveConditionals matches conditional creates and conditional updates
// inside the write transaction. Locks are taken in key order before any
// search, and held until the transaction ends, so the insert that follows
// cannot race another conditional write of the same query.
func (s *Store) resolveConditionals(ctx context.Context, tx pgx.Tx, ops []bundleOp, refMap map[string]string) error {
	type pending struct {
		idx int
		key string
	}
	var items []pending
	seen := map[string]struct{}{}
	var keys []string
	for i := range ops {
		if ops[i].condQuery == "" {
			continue
		}
		key, err := conditionalLockKey(tenant.From(ctx), ops[i].resourceType, ops[i].condQuery)
		if err != nil {
			return &BundleError{HTTPStatus: 400, Code: "invalid", EntryIndex: ops[i].origIndex, Diagnostics: err.Error()}
		}
		items = append(items, pending{i, key})
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := lockConditional(ctx, tx, key); err != nil {
			return internalBundleError(-1, err)
		}
	}
	for _, item := range items {
		op := &ops[item.idx]
		id, count, err := s.conditionalMatchOn(ctx, tx, op.resourceType, op.condQuery)
		if err != nil {
			return internalBundleError(op.origIndex, err)
		}
		if count > 1 {
			what := "conditional update"
			if op.condCreate {
				what = "If-None-Exist"
			}
			return &BundleError{
				HTTPStatus:  412,
				Code:        "conflict",
				EntryIndex:  op.origIndex,
				Diagnostics: fmt.Sprintf("%s matched %d resources", what, count),
			}
		}
		if op.condCreate {
			if count == 1 {
				op.skip = true
				op.skipStatus = "200 OK"
				op.skipResType = op.resourceType
				op.skipID = id
				if op.fullURL != "" && refMap != nil {
					refMap[op.fullURL] = op.resourceType + "/" + id
				}
				continue
			}
			if op.body != nil {
				if existingRT, ok := op.body["resourceType"].(string); ok && existingRT != "" && existingRT != op.resourceType {
					return &BundleError{HTTPStatus: 422, Code: "invalid", EntryIndex: op.origIndex,
						Diagnostics: fmt.Sprintf("body resourceType %q does not match request.url resource type %q", existingRT, op.resourceType)}
				}
			}
			if op.body == nil {
				op.body = map[string]any{}
			}
			op.body["resourceType"] = op.resourceType
			op.body["id"] = op.id
			continue
		}
		if count == 1 {
			op.id = id
			if op.fullURL != "" && refMap != nil {
				refMap[op.fullURL] = op.resourceType + "/" + id
			}
		}
	}
	return nil
}

// ConditionalMatch resolves a FHIR conditional query (e.g. "identifier=sys|val")
// against resourceType, returning the matched id when exactly one resource
// matches, the total match count, and any error. It backs conditional create/
// update/delete at both the Bundle and HTTP layers.
func (s *Store) ConditionalMatch(ctx context.Context, resourceType, rawQuery string) (id string, count int, err error) {
	return s.conditionalMatch(ctx, resourceType, rawQuery)
}

// conditionalMatch runs a search and returns the single matched id (if count==1)
// and the number of matches, capped at 2. FHIR's conditional create/update/delete
// decision needs only whether zero, exactly one, or more than one resource
// matches, so this fetches at most two rows (PageSize 2) with Total="none" —
// skipping the exact COUNT(*) that would otherwise scan the entire match set.
// The returned count is therefore 0, 1, or 2 (2 meaning "more than one"), which
// the callers already branch on (>1 → 412, ==1 → reuse/target, ==0 → create).
func (s *Store) conditionalMatch(ctx context.Context, resourceType, rawQuery string) (id string, count int, err error) {
	q, perr := url.ParseQuery(rawQuery)
	if perr != nil {
		return "", 0, perr
	}
	result, serr := s.Search(ctx, SearchParams{ResourceType: resourceType, Params: valuesToMap(q), PageSize: 2, Total: "none"})
	if serr != nil {
		return "", 0, serr
	}
	count = len(result.Entries)
	if count == 1 {
		id, _ = result.Entries[0]["id"].(string)
	}
	return id, count, nil
}

// controlParams add no predicate in applyParam (_sort only orders), so a query
// made of nothing else matches every resource of the type. _list is left out:
// Search turns it into an _id filter first.
var controlParams = []string{"_count", "_page", "_sort", "_include", "_revinclude", "_format", "_summary", "_elements", "_total"}

// IfNoneExistQuery returns the query of an If-None-Exist value. The spec form
// is the bare query, but some clients send "?query", "Type?query" or a full
// search URL, so anything up to the "?" is dropped. When the text before the
// "?" starts with "name=", the "?" is part of a value instead, unless the name
// has a "/" (a URL whose path holds an "="). A value without criteria,
// or with a parameter that has no value, is an error: it would match nothing
// and turn the conditional create into a plain create. Control params like
// _count are not criteria.
func IfNoneExistQuery(value string) (string, error) {
	value = strings.TrimSpace(value)
	before, after, found := strings.Cut(value, "?")
	if name, _, isQuery := strings.Cut(before, "="); found && (!isQuery || strings.Contains(name, "/")) {
		value = after
	}
	q, err := url.ParseQuery(value)
	if err != nil {
		return "", fmt.Errorf("invalid If-None-Exist %q: %v", value, err)
	}
	criteria := false
	for key, vals := range q {
		// Search splits values on ","; a blank alternative ("name=Smith,") can
		// match everything.
		for _, v := range vals {
			for _, alt := range strings.Split(v, ",") {
				if strings.TrimSpace(alt) == "" {
					return "", fmt.Errorf("If-None-Exist parameter %q has no value", key)
				}
			}
		}
		name, _, _ := strings.Cut(key, ":")
		criteria = criteria || !slices.Contains(controlParams, name)
	}
	if !criteria {
		return "", fmt.Errorf("If-None-Exist has no search criteria")
	}
	return value, nil
}

// ─── URL / reference helpers ───────────────────────────────────────────────────

// ParseEntryURL splits a Bundle entry.request.url into its parts, exposing
// parseEntryURL to the handler layer so both layers derive an entry's resource
// type the same way.
func ParseEntryURL(baseURL, raw string) (resourceType, id, versionID string, query url.Values, errMsg string) {
	return parseEntryURL(baseURL, raw)
}

// parseEntryURL splits a Bundle entry.request.url (relative to the FHIR base,
// or absolute under baseURL) into its parts. On a malformed URL it returns a
// non-empty error string.
func parseEntryURL(baseURL, raw string) (resourceType, id, versionID string, query url.Values, errMsg string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", "", nil, "entry.request.url is required"
	}
	// Strip an absolute base if present. Reject absolute URLs that point at a
	// different server — silently treating them as local paths could cause an
	// entry to operate on the wrong resource.
	if baseURL != "" && strings.HasPrefix(raw, baseURL) {
		raw = strings.TrimPrefix(raw, baseURL)
	} else if strings.Contains(raw, "://") {
		return "", "", "", nil, fmt.Sprintf("entry.request.url %q must be relative or under the server baseURL", raw)
	}
	raw = strings.TrimPrefix(raw, "/")

	path := raw
	if q := strings.IndexByte(raw, '?'); q >= 0 {
		path = raw[:q]
		parsed, err := url.ParseQuery(raw[q+1:])
		if err != nil {
			return "", "", "", nil, "invalid query string in entry.request.url"
		}
		query = parsed
	}

	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case len(parts) >= 4 && parts[2] == "_history":
		// Type/id/_history/vid
		return parts[0], parts[1], parts[3], query, ""
	case len(parts) == 2:
		return parts[0], parts[1], "", query, ""
	case len(parts) == 1:
		return parts[0], "", "", query, ""
	default:
		return "", "", "", nil, fmt.Sprintf("unsupported entry.request.url %q", raw)
	}
}

// assignedID returns the resource's own id if present, otherwise a new uuid.
func assignedID(body map[string]any) string {
	if body != nil {
		if id, ok := body["id"].(string); ok && id != "" {
			return id
		}
	}
	return uuid.NewString()
}

// rewriteReferences walks a resource and rewrites any {"reference": "<key>"}
// whose value matches a key in refMap (a urn:uuid or absolute URL) to the
// resolved "Type/id" form. It recurses through nested objects and arrays.
func rewriteReferences(node any, refMap map[string]string) {
	switch v := node.(type) {
	case map[string]any:
		if ref, ok := v["reference"].(string); ok {
			if resolved, found := refMap[ref]; found {
				v["reference"] = resolved
			}
		}
		for _, child := range v {
			rewriteReferences(child, refMap)
		}
	case []any:
		for _, child := range v {
			rewriteReferences(child, refMap)
		}
	}
}

// methodOrder gives the FHIR transaction processing order for a verb.
func methodOrder(method string) int {
	switch method {
	case "DELETE":
		return 0
	case "POST":
		return 1
	case "PUT":
		return 2
	case "PATCH":
		return 3
	default: // GET, HEAD
		return 4
	}
}

// ─── Small shared helpers ──────────────────────────────────────────────────────

func valuesToMap(v url.Values) map[string][]string {
	m := make(map[string][]string, len(v))
	for k, vs := range v {
		m[k] = vs
	}
	return m
}

func etag(res map[string]any) string {
	if v := metaVersionID(res); v != "" {
		return fmt.Sprintf(`W/"%s"`, v)
	}
	return ""
}

// parseETagVersion parses an ETag like W/"3" into its integer version.
func parseETagVersion(header string) (int, bool) {
	s := strings.TrimSpace(header)
	s = strings.TrimPrefix(s, "W/")
	s = strings.Trim(s, `"`)
	v, err := strconv.Atoi(s)
	return v, err == nil
}

func operationOutcomeMap(severity, code, diagnostics string) map[string]any {
	return map[string]any{
		"resourceType": "OperationOutcome",
		"issue": []any{map[string]any{
			"severity":    severity,
			"code":        code,
			"diagnostics": diagnostics,
		}},
	}
}

// searchsetBundle wraps search results in a minimal searchset Bundle for use as
// a GET response inside a transaction/batch response.
func searchsetBundle(result SearchResult) map[string]any {
	entries := make([]any, 0, len(result.Entries))
	for _, res := range result.Entries {
		entries = append(entries, map[string]any{
			"resource": res,
			"search":   map[string]any{"mode": "match"},
		})
	}
	return map[string]any{
		"resourceType": "Bundle",
		"type":         "searchset",
		"total":        result.Total,
		"entry":        entries,
	}
}

// storeErrToBundleErr maps a store CRUD error to the HTTP status a Bundle entry
// (or a failed transaction) should report.
func storeErrToBundleErr(err error) *BundleError {
	switch e := err.(type) {
	case NotFoundError:
		return &BundleError{HTTPStatus: 404, Code: "not-found", Diagnostics: e.Error()}
	case GoneError:
		return &BundleError{HTTPStatus: 410, Code: "deleted", Diagnostics: e.Error()}
	case ConflictError:
		return &BundleError{HTTPStatus: 412, Code: "conflict", Diagnostics: e.Error()}
	case MultipleMatchesError:
		return &BundleError{HTTPStatus: 412, Code: "conflict", Diagnostics: e.Error()}
	case WriteLimitError:
		return &BundleError{HTTPStatus: 413, Code: "too-costly", Diagnostics: e.Error()}
	case ReferentialIntegrityError:
		return &BundleError{HTTPStatus: 422, Code: "processing", Diagnostics: e.Error()}
	case ReferencedByError:
		return &BundleError{HTTPStatus: 409, Code: "conflict", Diagnostics: e.Error()}
	case *InvalidParamError:
		return &BundleError{HTTPStatus: 400, Code: "invalid", Diagnostics: e.Error()}
	case *UnsupportedParamError:
		return &BundleError{HTTPStatus: 400, Code: "not-supported", Diagnostics: e.Error()}
	default:
		return internalBundleError(0, err)
	}
}

func httpReason(status int) string {
	switch status {
	case 200:
		return "OK"
	case 201:
		return "Created"
	case 204:
		return "No Content"
	case 400:
		return "Bad Request"
	case 404:
		return "Not Found"
	case 405:
		return "Method Not Allowed"
	case 410:
		return "Gone"
	case 409:
		return "Conflict"
	case 412:
		return "Precondition Failed"
	case 422:
		return "Unprocessable Entity"
	default:
		return "Internal Server Error"
	}
}

// verbOrder returns op indices sorted into FHIR transaction processing order
// (DELETE, POST, PUT/PATCH, GET), stable within each verb.
func verbOrder(ops []bundleOp) []int {
	order := make([]int, len(ops))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return methodOrder(ops[order[a]].method) < methodOrder(ops[order[b]].method)
	})
	return order
}
