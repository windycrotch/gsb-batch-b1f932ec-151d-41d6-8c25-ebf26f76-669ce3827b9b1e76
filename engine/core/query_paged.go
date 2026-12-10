package core

import (
	"bytes"
	"container/heap"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"sort"
	"strings"
	"time"

	"rizzbase/engine/storage"
)

type queryCandidate struct {
	yap          Yap
	order        orderedValue
	numericOrder *big.Rat
}

type queryFieldValue struct {
	value   any
	present bool
}

type queryPathNode struct {
	indexes  []int
	children map[string]*queryPathNode
}

type candidateHeap struct {
	items   []queryCandidate
	orderBy *OrderBy
}

func queryPagedYapPage(
	path, passphrase, lobbyID string,
	options QueryOptions,
	filterValues []any,
	cursor queryCursor,
	lookup *scalarIndexLookup,
) (result QueryPage, resultErr error) {
	reader, err := storage.OpenPagedReader(path, passphrase)
	if err != nil {
		return QueryPage{}, err
	}
	defer func() {
		resultErr = errors.Join(resultErr, reader.Close())
	}()

	capacity := -1
	if options.Limit != nil {
		if *options.Limit == 0 {
			capacity = 0
		} else if *options.Limit < int(^uint(0)>>1) {
			capacity = *options.Limit + 1
		}
	}
	candidates := candidateHeap{orderBy: options.OrderBy}
	heap.Init(&candidates)
	queryPaths, queryValues := makeQueryPathTree(options, lookup)

	var cursorCandidate *queryCandidate
	if options.Cursor != "" {
		_, foundLobby, conflicted, err := scanPagedProject(reader, lobbyID, func(yap Yap) error {
			candidate, matched, err := makeQueryCandidate(yap, options, filterValues, queryPaths, queryValues, lobbyID, lookup)
			if err != nil {
				return err
			}
			if matched && yap.ID == cursor.ID {
				cursorCandidate = &candidate
			} else {
				clear(candidate.yap.Data)
			}
			return nil
		})
		if err != nil {
			return QueryPage{}, err
		}
		if conflicted {
			return QueryPage{}, ErrProjectSyncConflict
		}
		if !foundLobby {
			return QueryPage{}, ErrLobbyNotFound
		}
		if cursorCandidate == nil {
			return QueryPage{}, ErrInvalidCursor
		}
		if options.Limit != nil && *options.Limit == 0 {
			return QueryPage{Yaps: []Yap{}}, nil
		}
		if err := reader.Reset(); err != nil {
			return QueryPage{}, err
		}
	}

	if capacity == 0 {
		_, foundLobby, conflicted, err := scanPagedProject(reader, lobbyID, nil)
		if err != nil {
			return QueryPage{}, err
		}
		if conflicted {
			return QueryPage{}, ErrProjectSyncConflict
		}
		if !foundLobby {
			return QueryPage{}, ErrLobbyNotFound
		}
		return QueryPage{Yaps: []Yap{}}, nil
	}

	var after *queryCandidate
	if cursorCandidate != nil {
		after = cursorCandidate
	}
	_, foundLobby, conflicted, err := scanPagedProject(reader, lobbyID, func(yap Yap) error {
		candidate, matched, err := makeQueryCandidate(yap, options, filterValues, queryPaths, queryValues, lobbyID, lookup)
		if err != nil {
			return err
		}
		if !matched {
			clear(candidate.yap.Data)
			return nil
		}
		if after != nil && !candidateComesAfter(*after, candidate, options.OrderBy) {
			clear(candidate.yap.Data)
			return nil
		}
		if capacity < 0 || candidates.Len() < capacity {
			heap.Push(&candidates, candidate)
			return nil
		}
		if candidateComesBefore(candidate, candidates.items[0], options.OrderBy) {
			discarded := heap.Pop(&candidates).(queryCandidate)
			clear(discarded.yap.Data)
			heap.Push(&candidates, candidate)
		} else {
			clear(candidate.yap.Data)
		}
		return nil
	})
	if err != nil {
		return QueryPage{}, err
	}
	if conflicted {
		return QueryPage{}, ErrProjectSyncConflict
	}
	if !foundLobby {
		return QueryPage{}, ErrLobbyNotFound
	}

	sort.Slice(candidates.items, func(i, j int) bool {
		return candidateComesBefore(candidates.items[i], candidates.items[j], options.OrderBy)
	})
	yaps := make([]Yap, len(candidates.items))
	for i, candidate := range candidates.items {
		yaps[i] = candidate.yap
	}
	page := QueryPage{Yaps: yaps}
	if options.Limit != nil && len(yaps) > *options.Limit {
		page.Yaps = yaps[:*options.Limit]
		if *options.Limit > 0 {
			page.NextCursor, err = encodeCursor(page.Yaps[len(page.Yaps)-1].ID, path, lobbyID, options)
			if err != nil {
				return QueryPage{}, err
			}
		}
	}
	return page, nil
}

func makeQueryCandidate(
	yap Yap,
	options QueryOptions,
	filterValues []any,
	queryPaths *queryPathNode,
	queryValues []queryFieldValue,
	lobbyID string,
	lookup *scalarIndexLookup,
) (queryCandidate, bool, error) {
	candidate := queryCandidate{yap: Yap{ID: yap.ID}}
	if len(options.Where) == 0 && options.OrderBy == nil {
		candidate.yap.Data = append(json.RawMessage(nil), yap.Data...)
		return candidate, true, nil
	}
	for i := range queryValues {
		queryValues[i] = queryFieldValue{}
	}
	if err := extractQueryPaths(yap.Data, queryPaths, queryValues); err != nil {
		return queryCandidate{}, false, err
	}
	for i, filter := range options.Where {
		value := queryValues[i]
		if indexed, present, ok := lookup.get(filter.Field, lobbyID, yap.ID); ok {
			value = queryFieldValue{value: indexed, present: present}
		}
		if !value.present || !compare(value.value, filter.Operator, filterValues[i]) {
			return queryCandidate{}, false, nil
		}
	}
	candidate.yap.Data = append(json.RawMessage(nil), yap.Data...)
	if options.OrderBy != nil {
		value := queryValues[len(options.Where)]
		if indexed, present, ok := lookup.get(options.OrderBy.Field, lobbyID, yap.ID); ok {
			value = queryFieldValue{value: indexed, present: present}
		}
		class, comparable := orderValue(value.value, value.present)
		candidate.order = orderedValue{class: class, value: comparable}
		if number, ok := comparable.(json.Number); ok {
			candidate.numericOrder, _ = new(big.Rat).SetString(string(number))
		}
	}
	return candidate, true, nil
}

func makeQueryPathTree(options QueryOptions, lookup *scalarIndexLookup) (*queryPathNode, []queryFieldValue) {
	root := &queryPathNode{children: make(map[string]*queryPathNode)}
	count := len(options.Where)
	for index, filter := range options.Where {
		if !lookup.has(filter.Field) {
			insertQueryPath(root, strings.Split(filter.Field, "."), index)
		}
	}
	if options.OrderBy != nil {
		if !lookup.has(options.OrderBy.Field) {
			insertQueryPath(root, strings.Split(options.OrderBy.Field, "."), count)
		}
		count++
	}
	return root, make([]queryFieldValue, count)
}

func insertQueryPath(root *queryPathNode, segments []string, index int) {
	node := root
	for _, segment := range segments {
		if node.children == nil {
			node.children = make(map[string]*queryPathNode)
		}
		if node.children[segment] == nil {
			node.children[segment] = &queryPathNode{children: make(map[string]*queryPathNode)}
		}
		node = node.children[segment]
	}
	node.indexes = append(node.indexes, index)
}

func extractQueryPaths(data []byte, root *queryPathNode, values []queryFieldValue) error {
	if root == nil || len(root.children) == 0 {
		return nil
	}
	return extractQueryPathsFromValue(data, root, values)
}

func extractQueryPathsFromValue(data []byte, node *queryPathNode, values []queryFieldValue) error {
	start := skipJSONWhitespace(data, 0)
	if start >= len(data) || data[start] != '{' {
		return nil
	}
	position := start + 1
	for {
		position = skipJSONWhitespace(data, position)
		if position >= len(data) || data[position] == '}' {
			return nil
		}
		keyStart := position
		keyEnd, err := jsonStringEnd(data, keyStart)
		if err != nil {
			return err
		}
		position = skipJSONWhitespace(data, keyEnd)
		if position >= len(data) || data[position] != ':' {
			return errors.New("invalid Yap JSON object")
		}
		valueStart := skipJSONWhitespace(data, position+1)
		valueEnd, err := jsonValueEnd(data, valueStart)
		if err != nil {
			return err
		}
		rawKey := data[keyStart:keyEnd]
		child := node.children[string(rawKey[1:len(rawKey)-1])]
		if child == nil && bytes.IndexByte(rawKey, '\\') >= 0 {
			var key string
			if err := json.Unmarshal(rawKey, &key); err != nil {
				return err
			}
			child = node.children[key]
		}
		if child != nil {
			clearQueryPathValues(child, values)
			if len(child.indexes) != 0 {
				value, err := decodeValue(data[valueStart:valueEnd])
				if err != nil {
					return err
				}
				for _, index := range child.indexes {
					values[index] = queryFieldValue{value: value, present: true}
				}
			}

			if len(child.children) != 0 {
				if err := extractQueryPathsFromValue(data[valueStart:valueEnd], child, values); err != nil {
					return err
				}
			}
		}
		position = skipJSONWhitespace(data, valueEnd)
		if position >= len(data) || data[position] == '}' {
			return nil
		}
		if data[position] != ',' {
			return errors.New("invalid Yap JSON object")
		}
		position++
	}
}

func clearQueryPathValues(node *queryPathNode, values []queryFieldValue) {
	for _, index := range node.indexes {
		values[index] = queryFieldValue{}
	}
	for _, child := range node.children {
		clearQueryPathValues(child, values)
	}
}

func jsonStringEnd(data []byte, start int) (int, error) {
	if start >= len(data) || data[start] != '"' {
		return 0, errors.New("invalid Yap JSON object key")
	}
	for position := start + 1; position < len(data); position++ {
		switch data[position] {
		case '\\':
			position++
		case '"':
			return position + 1, nil
		}
	}
	return 0, errors.New("unterminated Yap JSON string")
}

func jsonValueEnd(data []byte, start int) (int, error) {
	if start >= len(data) {
		return 0, errors.New("missing Yap JSON value")
	}
	switch data[start] {
	case '"':
		return jsonStringEnd(data, start)
	case '{', '[':
		depth := 0
		inString := false
		escaped := false
		for position := start; position < len(data); position++ {
			character := data[position]
			if inString {
				if escaped {
					escaped = false
				} else if character == '\\' {
					escaped = true
				} else if character == '"' {
					inString = false
				}
				continue
			}
			switch character {
			case '"':
				inString = true
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return position + 1, nil
				}
			}
		}
		return 0, errors.New("unterminated Yap JSON value")
	default:
		position := start
		for position < len(data) {
			switch data[position] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return position, nil
			default:
				position++
			}
		}
		return position, nil
	}
}

func skipJSONWhitespace(data []byte, position int) int {
	for position < len(data) {
		switch data[position] {
		case ' ', '\t', '\n', '\r':
			position++
		default:
			return position
		}
	}
	return position
}

func candidateComesBefore(left, right queryCandidate, orderBy *OrderBy) bool {
	if orderBy == nil {
		return left.yap.ID < right.yap.ID
	}
	if left.order.class != right.order.class {
		return left.order.class < right.order.class
	}
	if left.order.class == 2 {
		return left.yap.ID < right.yap.ID
	}
	var comparison int
	if left.numericOrder != nil && right.numericOrder != nil {
		comparison = left.numericOrder.Cmp(right.numericOrder)
	} else {
		comparison = compareOrder(left.order.value, right.order.value)
	}
	if comparison == 0 {
		return left.yap.ID < right.yap.ID
	}
	if orderBy.Direction == "desc" {
		return comparison > 0
	}
	return comparison < 0
}

func candidateComesAfter(cursor, candidate queryCandidate, orderBy *OrderBy) bool {
	return candidateComesBefore(cursor, candidate, orderBy)
}

func (h candidateHeap) Len() int { return len(h.items) }
func (h candidateHeap) Less(i, j int) bool {
	return candidateComesBefore(h.items[j], h.items[i], h.orderBy)
}
func (h candidateHeap) Swap(i, j int) { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *candidateHeap) Push(value any) {
	h.items = append(h.items, value.(queryCandidate))
}
func (h *candidateHeap) Pop() any {
	last := len(h.items) - 1
	value := h.items[last]
	h.items[last] = queryCandidate{}
	h.items = h.items[:last]
	return value
}

func scanPagedProject(reader io.Reader, lobbyID string, visit func(Yap) error) (
	hasLobby, foundLobby, conflicted bool, resultErr error,
) {
	decoder := json.NewDecoder(reader)
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return false, false, false, errors.New("invalid project data: expected an object")
	}
	seen := make(map[string]struct{}, 7)
	var version int
	var projectID, name string
	var createdAt time.Time
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return false, false, false, fmt.Errorf("invalid project data: %w", err)
		}
		key, ok := token.(string)
		if !ok {
			return false, false, false, errors.New("invalid project data: object key is not a string")
		}
		if _, exists := seen[key]; exists {
			return false, false, false, fmt.Errorf("invalid project data: duplicate field %q", key)
		}
		seen[key] = struct{}{}
		switch key {
		case "version":
			err = decoder.Decode(&version)
		case "projectId":
			err = decoder.Decode(&projectID)
		case "name":
			err = decoder.Decode(&name)
		case "createdAt":
			err = decoder.Decode(&createdAt)
		case "lobbies":
			hasLobby, foundLobby, err = scanPagedLobbies(decoder, lobbyID, visit)
		case "events":
			err = scanPagedEvents(decoder)
		case "batchCommits":
			// Batch receipts are irrelevant to query scanning; skip the array.
			err = skipJSONValue(decoder)
		case "sync":
			conflicted, err = scanPagedSync(decoder, lobbyID)
		default:
			return false, false, false, fmt.Errorf("invalid project data: unknown field %q", key)
		}
		if err != nil {
			return false, false, false, fmt.Errorf("invalid project data: %w", err)
		}
	}
	if _, err := decoder.Token(); err != nil {
		return false, false, false, fmt.Errorf("invalid project data: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return false, false, false, errors.New("invalid trailing project data")
	}
	if version != 1 || strings.TrimSpace(name) == "" || len(name) > 256 || createdAt.IsZero() {
		return false, false, false, errors.New("invalid project metadata")
	}
	if projectID != "" && !validID(projectID) {
		return false, false, false, errors.New("invalid project ID")
	}
	return hasLobby, foundLobby, conflicted, nil
}

func scanPagedLobbies(decoder *json.Decoder, lobbyID string, visit func(Yap) error) (bool, bool, error) {
	token, err := decoder.Token()
	if err != nil {
		return false, false, err
	}
	if token == nil {
		return false, false, nil
	}
	if token != json.Delim('{') {
		return false, false, errors.New("lobbies must be an object")
	}
	found := false
	hasLobby := false
	previousID := ""
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return false, false, err
		}
		id, ok := token.(string)
		if !ok {
			return false, false, errors.New("lobby ID must be a string")
		}
		if id <= previousID {
			return false, false, errors.New("lobby IDs are not in canonical order")
		}
		previousID = id
		if id == lobbyID {
			if !validID(id) {
				return false, false, errors.New("invalid lobby ID")
			}
			hasLobby = true
			if err := scanPagedLobby(decoder, id, visit); err != nil {
				return false, false, err
			}
			found = true
			continue
		}
		if err := skipJSONValue(decoder); err != nil {
			return false, false, err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return false, false, err
	}
	return hasLobby, found, nil
}

func scanPagedEvents(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if token == nil {
		return nil
	}
	if token != json.Delim('[') {
		return errors.New("project events must be an array")
	}
	for decoder.More() {
		var event Event
		if err := decoder.Decode(&event); err != nil {
			return err
		}
		if !validID(event.ID) || strings.TrimSpace(event.Kind) == "" ||
			len(event.Kind) > 256 || event.CreatedAt.IsZero() || !json.Valid(event.Data) {
			clear(event.Data)
			return errors.New("invalid event data")
		}
		clear(event.Data)
	}
	if _, err := decoder.Token(); err != nil {
		return err
	}
	return nil
}

func scanPagedLobby(decoder *json.Decoder, lobbyID string, visit func(Yap) error) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if token != json.Delim('{') {
		return errors.New("lobby must be an object")
	}
	seen := make(map[string]struct{}, 4)
	var id, name string
	var createdAt time.Time
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return errors.New("lobby field name must be a string")
		}
		if _, exists := seen[key]; exists {
			return fmt.Errorf("duplicate lobby field %q", key)
		}
		seen[key] = struct{}{}
		switch key {
		case "id":
			err = decoder.Decode(&id)
		case "name":
			err = decoder.Decode(&name)
		case "createdAt":
			err = decoder.Decode(&createdAt)
		case "yaps":
			err = scanPagedYaps(decoder, visit)
		default:
			return fmt.Errorf("unknown lobby field %q", key)
		}
		if err != nil {
			return err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return err
	}
	if id != lobbyID || strings.TrimSpace(name) == "" || createdAt.IsZero() {
		return errors.New("invalid lobby data")
	}
	return nil
}

func scanPagedYaps(decoder *json.Decoder, visit func(Yap) error) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if token == nil {
		return nil
	}
	if token != json.Delim('{') {
		return errors.New("lobby Yaps must be an object")
	}
	previousID := ""
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		id, ok := token.(string)
		if !ok || !validID(id) {
			return errors.New("invalid Yap ID")
		}
		if id <= previousID {
			return errors.New("Yap IDs are not in canonical order")
		}
		previousID = id
		var data json.RawMessage
		if err := decoder.Decode(&data); err != nil {
			return err
		}
		if visit != nil {
			if err := visit(Yap{ID: id, Data: data}); err != nil {
				clear(data)
				return err
			}
		}
		clear(data)
	}
	if _, err := decoder.Token(); err != nil {
		return err
	}
	return nil
}

func scanPagedSync(decoder *json.Decoder, lobbyID string) (bool, error) {
	token, err := decoder.Token()
	if err != nil {
		return false, err
	}
	if token == nil {
		return false, nil
	}
	if token != json.Delim('{') {
		return false, errors.New("project sync state must be an object")
	}
	seen := make(map[string]struct{}, 5)
	conflicted := false
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return false, err
		}
		key, ok := token.(string)
		if !ok {
			return false, errors.New("project sync field name must be a string")
		}
		if _, exists := seen[key]; exists {
			return false, fmt.Errorf("duplicate project sync field %q", key)
		}
		seen[key] = struct{}{}
		switch key {
		case "ownerPublicKey", "membershipHistory", "operations", "identityEnvelope":
			err = skipJSONValue(decoder)
		case "conflicts":
			conflicted, err = scanPagedConflicts(decoder, lobbyID)
		default:
			return false, fmt.Errorf("unknown project sync field %q", key)
		}
		if err != nil {
			return false, err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return false, err
	}
	return conflicted, nil
}

func scanPagedConflicts(decoder *json.Decoder, lobbyID string) (bool, error) {
	token, err := decoder.Token()
	if err != nil {
		return false, err
	}
	if token == nil {
		return false, nil
	}
	if token != json.Delim('[') {
		return false, errors.New("project sync conflicts must be an array")
	}
	conflicted := false
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return false, err
		}
		if token != json.Delim('{') {
			return false, errors.New("project sync conflict must be an object")
		}
		seen := make(map[string]struct{}, 2)
		var key string
		for decoder.More() {
			token, err := decoder.Token()
			if err != nil {
				return false, err
			}
			field, ok := token.(string)
			if !ok {
				return false, errors.New("project sync conflict field name must be a string")
			}
			if _, exists := seen[field]; exists {
				return false, fmt.Errorf("duplicate project sync conflict field %q", field)
			}
			seen[field] = struct{}{}
			switch field {
			case "key":
				err = decoder.Decode(&key)
			case "operations":
				err = skipJSONValue(decoder)
			default:
				return false, fmt.Errorf("unknown project sync conflict field %q", field)
			}
			if err != nil {
				return false, err
			}
		}
		if _, err := decoder.Token(); err != nil {
			return false, err
		}
		target, parseErr := parseProjectSyncTarget(key)
		if parseErr != nil || target.lobbyID == lobbyID {
			conflicted = true
		}
	}
	if _, err := decoder.Token(); err != nil {
		return false, err
	}
	return conflicted, nil
}

func skipJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, isDelimiter := token.(json.Delim)
	if !isDelimiter {
		return nil
	}
	switch delim {
	case '{':
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			if _, ok := key.(string); !ok {
				return errors.New("JSON object key is not a string")
			}
			if err := skipJSONValue(decoder); err != nil {
				return err
			}
		}
		end, err := decoder.Token()
		if err != nil {
			return err
		}
		if end != json.Delim('}') {
			return errors.New("invalid JSON object")
		}
	case '[':
		for decoder.More() {
			if err := skipJSONValue(decoder); err != nil {
				return err
			}
		}
		end, err := decoder.Token()
		if err != nil {
			return err
		}
		if end != json.Delim(']') {
			return errors.New("invalid JSON array")
		}
	default:
		return errors.New("unexpected JSON delimiter")
	}
	return nil
}
