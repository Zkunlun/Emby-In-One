package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
)

const mergePolicyExact = "exact-version-v1"
const mergePolicyLegacy = "legacy-preserved"
const mergePolicyUnresolved = "unresolved-item-v1"
const mergePolicyWork = "work-identity-v2"

var errMergeStoreUnavailable = errors.New("merge associations require an open persistent store")
var errMergeAssociationConflict = errors.New("merge member belongs to a preserved legacy identity")

type mergeItemKey struct{ ServerID, ItemID string }

type mergeMemberKey struct {
	ServerID string
	ItemID   string
	SourceID string
}

func mergeRefKey(ref mergeVersionRef) mergeMemberKey {
	return mergeMemberKey{ref.ServerID, ref.ItemID, ref.MediaSourceID}
}

type mergeStoredMember struct {
	Ref           mergeVersionRef
	Runtime       playbackTickValue
	RuntimeOrigin string
	Identity      mergeIdentity
	Parent        *mergeSeriesEvidence
	Season        playbackTickValue
	Episode       playbackTickValue
}

type mergeStoredProof struct {
	Left          mergeStoredMember
	Right         mergeStoredMember
	ParentGroupID string
	Policy        string
}

type mergeLegacyVersions struct {
	ServerID  string
	ItemID    string
	SourceIDs []string
}

type mergeStoredGroup struct {
	VirtualID      string
	MediaType      string
	Policy         string
	Members        []mergeStoredMember
	LegacyItems    []AdditionalInstance
	Aliases        []string
	Proofs         []mergeStoredProof
	LegacyVersions []mergeLegacyVersions
	ServerOrder    []string `json:",omitempty"`
}

type mergeStoreState struct {
	Groups  map[string]*mergeStoredGroup
	Owners  map[mergeMemberKey]string
	Aliases map[string]string
	Items   map[mergeItemKey]map[string]bool
	// Work is a derived lookup index only. The persisted group snapshots remain
	// authoritative and every candidate found here is revalidated by merge policy.
	Work map[string]map[string]bool
	// RoutingMismatch tracks canonical group IDs whose persisted id_mappings or
	// id_additional_instances rows disagreed with the snapshot at load time.
	// Groups in this set bypass the delete fast path and force a full SQL rewrite.
	RoutingMismatch map[string]bool
	// RoutingMismatchSources maps canonical group IDs with a routing mismatch to
	// every server ID observed in their mismatched persisted routing rows, so
	// deleting a source present only in persisted routing still repairs it.
	RoutingMismatchSources map[string]map[string]bool
}

func emptyMergeStoreState() mergeStoreState {
	return mergeStoreState{
		Groups: map[string]*mergeStoredGroup{}, Owners: map[mergeMemberKey]string{},
		Aliases: map[string]string{}, Items: map[mergeItemKey]map[string]bool{},
		Work:                   map[string]map[string]bool{},
		RoutingMismatch:        map[string]bool{},
		RoutingMismatchSources: map[string]map[string]bool{},
	}
}

func cloneMergeMember(member mergeStoredMember) mergeStoredMember {
	copy := member
	copy.Identity = cloneMergeIdentity(member.Identity)
	if member.Parent != nil {
		parent := *member.Parent
		parent.Identity = cloneMergeIdentity(member.Parent.Identity)
		copy.Parent = &parent
	}
	return copy
}

func cloneMergeGroup(group *mergeStoredGroup) *mergeStoredGroup {
	if group == nil {
		return nil
	}
	copy := *group
	if group.Members != nil {
		copy.Members = make([]mergeStoredMember, len(group.Members))
		for i, member := range group.Members {
			copy.Members[i] = cloneMergeMember(member)
		}
	}
	copy.LegacyItems = slices.Clone(group.LegacyItems)
	copy.Aliases = slices.Clone(group.Aliases)
	copy.ServerOrder = slices.Clone(group.ServerOrder)
	if group.Proofs != nil {
		copy.Proofs = make([]mergeStoredProof, len(group.Proofs))
		for i, proof := range group.Proofs {
			copy.Proofs[i] = mergeStoredProof{
				Left:          cloneMergeMember(proof.Left),
				Right:         cloneMergeMember(proof.Right),
				ParentGroupID: proof.ParentGroupID,
				Policy:        proof.Policy,
			}
		}
	}
	if group.LegacyVersions != nil {
		copy.LegacyVersions = make([]mergeLegacyVersions, len(group.LegacyVersions))
		for i, version := range group.LegacyVersions {
			copy.LegacyVersions[i] = mergeLegacyVersions{
				ServerID:  version.ServerID,
				ItemID:    version.ItemID,
				SourceIDs: slices.Clone(version.SourceIDs),
			}
		}
	}
	return &copy
}

func cloneMergeIdentity(identity mergeIdentity) mergeIdentity {
	copy := identity
	copy.ProviderIDs = maps.Clone(identity.ProviderIDs)
	return copy
}

func mergeGroupWorkKeys(group *mergeStoredGroup) []string {
	if group == nil || (group.MediaType != "Movie" && group.MediaType != "Series") {
		return nil
	}
	seen := map[string]bool{}
	var keys []string
	for _, member := range group.Members {
		if member.Ref.MediaSourceID != "" || member.Identity.Type != group.MediaType {
			continue
		}
		candidate := mergeCandidate{Identity: member.Identity}
		for _, key := range candidate.lookupKeys() {
			if key != "" && !seen[key] {
				seen[key] = true
				keys = append(keys, key)
			}
		}
	}
	return keys
}

func addMergeGroupWorkIndex(state *mergeStoreState, group *mergeStoredGroup) {
	if state == nil || group == nil || group.VirtualID == "" {
		return
	}
	if state.Work == nil {
		state.Work = map[string]map[string]bool{}
	}
	for _, key := range mergeGroupWorkKeys(group) {
		if state.Work[key] == nil {
			state.Work[key] = map[string]bool{}
		}
		state.Work[key][group.VirtualID] = true
	}
}

func removeMergeGroupWorkIndex(state *mergeStoreState, group *mergeStoredGroup) {
	if state == nil || group == nil {
		return
	}
	for _, key := range mergeGroupWorkKeys(group) {
		delete(state.Work[key], group.VirtualID)
		if len(state.Work[key]) == 0 {
			delete(state.Work, key)
		}
	}
}

type historicalMergeWorkCandidate struct {
	VirtualID string
	Candidate mergeCandidate
}

// HistoricalWorkCandidates returns source-qualified persisted work anchors that
// share at least one lookup hint with candidate. Lookup hints are not equality
// proof; callers must still run the normal pairwise merge policy.
func (s *IDStore) HistoricalWorkCandidates(candidate mergeCandidate) []historicalMergeWorkCandidate {
	if candidate.Identity.Type != "Movie" && candidate.Identity.Type != "Series" {
		return nil
	}
	keys := candidate.lookupKeys()
	if len(keys) == 0 {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	ids := map[string]bool{}
	for _, key := range keys {
		for id := range s.mergeState.Work[key] {
			ids[s.canonicalMergeIDLocked(id)] = true
		}
	}
	ordered := make([]string, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	sort.Strings(ordered)
	var result []historicalMergeWorkCandidate
	for _, id := range ordered {
		group := s.mergeState.Groups[id]
		if group == nil || group.MediaType != candidate.Identity.Type {
			continue
		}
		for _, member := range group.Members {
			if member.Ref.MediaSourceID != "" || member.Identity.Type != group.MediaType {
				continue
			}
			result = append(result, historicalMergeWorkCandidate{
				VirtualID: id,
				Candidate: mergeCandidate{ServerID: member.Ref.ServerID, ItemID: member.Ref.ItemID, Identity: cloneMergeIdentity(member.Identity)},
			})
		}
	}
	return result
}

func (s *IDStore) initMergeSchema() error {
	return s.db.withWriteTx(func() error {
		return s.db.exec(`
CREATE TABLE IF NOT EXISTS media_merge_groups (
 virtual_id TEXT PRIMARY KEY, snapshot TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS media_merge_members (
 server_id TEXT NOT NULL, item_id TEXT NOT NULL, source_id TEXT NOT NULL,
 virtual_id TEXT NOT NULL,
 PRIMARY KEY(server_id, item_id, source_id)
);
CREATE INDEX IF NOT EXISTS idx_media_merge_group ON media_merge_members(virtual_id);
CREATE TABLE IF NOT EXISTS media_merge_aliases (
 alias_id TEXT PRIMARY KEY, virtual_id TEXT NOT NULL
);
`)
	})
}

func (s *IDStore) loadMergeGroupsLocked(duplicateRoutingIDs map[string]bool) error {
	next := emptyMergeStoreState()
	stmt, err := s.db.prepare(`SELECT virtual_id, snapshot FROM media_merge_groups ORDER BY virtual_id`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	for {
		row, err := stmt.step()
		if err != nil {
			return err
		}
		if !row {
			break
		}
		var group mergeStoredGroup
		if err := json.Unmarshal([]byte(stmt.columnText(1)), &group); err != nil {
			return fmt.Errorf("merge snapshot: %w", err)
		}
		if group.VirtualID != stmt.columnText(0) || !validStoredMergeGroup(&group) {
			return errors.New("invalid merge group snapshot")
		}
		if s.virtualToOriginal[group.VirtualID] == nil {
			return errors.New("merge group has no virtual locator")
		}
		next.Groups[group.VirtualID] = &group
		addMergeGroupWorkIndex(&next, &group)
		for _, member := range group.Members {
			key := mergeRefKey(member.Ref)
			if _, duplicate := next.Owners[key]; duplicate {
				return errors.New("duplicate merge member ownership")
			}
			next.Owners[key] = group.VirtualID
			itemKey := mergeItemKey{key.ServerID, key.ItemID}
			if next.Items[itemKey] == nil {
				next.Items[itemKey] = map[string]bool{}
			}
			next.Items[itemKey][group.VirtualID] = true
		}
		for _, alias := range group.Aliases {
			if alias == group.VirtualID || alias == "" || s.virtualToOriginal[alias] == nil {
				return errors.New("invalid merge alias")
			}
			if _, exists := next.Aliases[alias]; exists {
				return errors.New("duplicate merge alias")
			}
			next.Aliases[alias] = group.VirtualID
		}
	}
	for alias := range next.Aliases {
		if next.Groups[alias] != nil {
			return errors.New("merge alias is a canonical group")
		}
	}
	// Cross-check the UNIQUE lookup tables against snapshots. Corruption is not
	// silently accepted as an unqualified whole-item association.
	memberStmt, err := s.db.prepare(`SELECT server_id, item_id, source_id, virtual_id FROM media_merge_members`)
	if err != nil {
		return err
	}
	defer memberStmt.finalize()
	memberCount := 0
	for {
		row, err := memberStmt.step()
		if err != nil {
			return err
		}
		if !row {
			break
		}
		key := mergeMemberKey{memberStmt.columnText(0), memberStmt.columnText(1), memberStmt.columnText(2)}
		if next.Owners[key] != memberStmt.columnText(3) {
			return errors.New("merge member index disagrees with snapshot")
		}
		memberCount++
	}
	if memberCount != len(next.Owners) {
		return errors.New("merge member index incomplete")
	}
	aliasStmt, err := s.db.prepare(`SELECT alias_id, virtual_id FROM media_merge_aliases`)
	if err != nil {
		return err
	}
	defer aliasStmt.finalize()
	aliasCount := 0
	for {
		row, err := aliasStmt.step()
		if err != nil {
			return err
		}
		if !row {
			break
		}
		if next.Aliases[aliasStmt.columnText(0)] != aliasStmt.columnText(1) {
			return errors.New("merge alias index disagrees with snapshot")
		}
		aliasCount++
	}
	if aliasCount != len(next.Aliases) {
		return errors.New("merge alias index incomplete")
	}
	recordMismatch := func(groupID string, entry *idEntry) {
		next.RoutingMismatch[groupID] = true
		if entry == nil {
			return
		}
		sources := next.RoutingMismatchSources[groupID]
		if sources == nil {
			sources = map[string]bool{}
			next.RoutingMismatchSources[groupID] = sources
		}
		if entry.ServerID != "" {
			sources[entry.ServerID] = true
		}
		for _, inst := range entry.OtherInstances {
			if inst.ServerID != "" {
				sources[inst.ServerID] = true
			}
		}
	}
	groupInstances := make(map[string][]AdditionalInstance, len(next.Groups))
	for id, group := range next.Groups {
		expected := mergeGroupInstances(group)
		groupInstances[id] = expected
		if !routingMatchesInstances(s.virtualToOriginal[id], duplicateRoutingIDs[id], expected) {
			recordMismatch(id, s.virtualToOriginal[id])
		}
		for _, alias := range group.Aliases {
			if !routingMatchesInstances(s.virtualToOriginal[alias], duplicateRoutingIDs[alias], expected) {
				recordMismatch(id, s.virtualToOriginal[alias])
			}
		}
	}
	s.mergeState = next
	for id, group := range next.Groups {
		s.projectMergeGroupInstancesLocked(group, groupInstances[id])
	}
	return nil
}

func routingMatchesInstances(entry *idEntry, duplicate bool, expected []AdditionalInstance) bool {
	if entry == nil || duplicate || len(expected) == 0 {
		return false
	}
	if entry.OriginalID != expected[0].OriginalID || entry.ServerID != expected[0].ServerID {
		return false
	}
	wantSecondary := expected[1:]
	if len(entry.OtherInstances) != len(wantSecondary) {
		return false
	}
	if len(wantSecondary) == 0 {
		return true
	}
	if len(wantSecondary) <= 8 {
		for _, want := range wantSecondary {
			found := false
			for _, got := range entry.OtherInstances {
				if got == want {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	}
	wantSet := make(map[AdditionalInstance]struct{}, len(wantSecondary))
	for _, want := range wantSecondary {
		wantSet[want] = struct{}{}
	}
	if len(wantSet) != len(wantSecondary) {
		return false
	}
	for _, got := range entry.OtherInstances {
		if _, ok := wantSet[got]; !ok {
			return false
		}
		delete(wantSet, got)
	}
	return len(wantSet) == 0
}

func validStoredMergeGroup(group *mergeStoredGroup) bool {
	if strings.TrimSpace(group.VirtualID) == "" ||
		(group.Policy != mergePolicyExact && group.Policy != mergePolicyLegacy && group.Policy != mergePolicyUnresolved && group.Policy != mergePolicyWork) ||
		(group.MediaType != "Movie" && group.MediaType != "Episode" && group.MediaType != "Series" && group.MediaType != "Season") ||
		(len(group.Members) == 0 && len(group.LegacyItems) == 0) {
		return false
	}
	if group.Policy == mergePolicyExact && len(group.LegacyItems) != 0 {
		return false
	}
	for _, item := range group.LegacyItems {
		if strings.TrimSpace(item.ServerID) == "" || strings.TrimSpace(item.OriginalID) == "" {
			return false
		}
	}
	for _, member := range group.Members {
		if strings.TrimSpace(member.Ref.ServerID) == "" || strings.TrimSpace(member.Ref.ItemID) == "" ||
			member.Identity.Type != group.MediaType {
			return false
		}
		if (group.MediaType == "Movie" || group.MediaType == "Episode") && strings.TrimSpace(member.Ref.MediaSourceID) == "" {
			if member.Ref.SourceIndex != -1 || (group.Policy != mergePolicyWork && (group.Policy != mergePolicyUnresolved || len(group.Members) != 1 || len(group.LegacyItems) != 0 || len(group.Proofs) != 0)) {
				return false
			}
		}
		if group.Policy == mergePolicyUnresolved && (member.Ref.MediaSourceID != "" || (group.MediaType != "Movie" && group.MediaType != "Episode")) {
			return false
		}
		if (group.MediaType == "Series" || group.MediaType == "Season") && member.Ref.MediaSourceID != "" {
			return false
		}
	}
	return true
}

func (s *IDStore) canonicalMergeIDLocked(id string) string {
	if canonical := s.mergeState.Aliases[id]; canonical != "" {
		return canonical
	}
	return id
}

func (s *IDStore) storedMergeGroupLocked(id string) *mergeStoredGroup {
	return s.mergeState.Groups[s.canonicalMergeIDLocked(id)]
}

func mergeGroupInstances(group *mergeStoredGroup) []AdditionalInstance {
	natural := mergeGroupInstancesNatural(group)
	if len(natural) == 0 || group == nil || len(group.ServerOrder) == 0 {
		return natural
	}
	buckets := make(map[string][]AdditionalInstance)
	naturalServers := make([]string, 0)
	for _, inst := range natural {
		if _, exists := buckets[inst.ServerID]; !exists {
			naturalServers = append(naturalServers, inst.ServerID)
		}
		buckets[inst.ServerID] = append(buckets[inst.ServerID], inst)
	}
	result := make([]AdditionalInstance, 0, len(natural))
	emitted := make(map[string]bool, len(buckets))
	for _, server := range group.ServerOrder {
		if emitted[server] {
			continue
		}
		if items := buckets[server]; len(items) > 0 {
			emitted[server] = true
			result = append(result, items...)
		}
	}
	for _, server := range naturalServers {
		if emitted[server] {
			continue
		}
		emitted[server] = true
		result = append(result, buckets[server]...)
	}
	return result
}

func mergeGroupInstancesNatural(group *mergeStoredGroup) []AdditionalInstance {
	if group == nil {
		return nil
	}
	total := len(group.LegacyItems) + len(group.Members)
	if total == 0 {
		return nil
	}
	if len(group.LegacyItems) > 0 && len(group.Members) > 0 {
		legacySet := make(map[AdditionalInstance]struct{}, len(group.LegacyItems))
		for _, item := range group.LegacyItems {
			legacySet[item] = struct{}{}
		}
		membersByServer := make(map[string][]AdditionalInstance)
		memberSeen := make(map[AdditionalInstance]struct{}, len(group.Members))
		for _, member := range group.Members {
			inst := AdditionalInstance{OriginalID: member.Ref.ItemID, ServerID: member.Ref.ServerID}
			if _, ok := legacySet[inst]; ok {
				continue
			}
			if _, dup := memberSeen[inst]; dup {
				continue
			}
			memberSeen[inst] = struct{}{}
			membersByServer[inst.ServerID] = append(membersByServer[inst.ServerID], inst)
		}
		result := make([]AdditionalInstance, 0, total)
		seen := make(map[AdditionalInstance]struct{}, total)
		promotedServer := make(map[string]bool, len(membersByServer))
		for _, item := range group.LegacyItems {
			if !promotedServer[item.ServerID] {
				promotedServer[item.ServerID] = true
				for _, newer := range membersByServer[item.ServerID] {
					if _, dup := seen[newer]; !dup {
						seen[newer] = struct{}{}
						result = append(result, newer)
					}
				}
			}
			if _, dup := seen[item]; !dup {
				seen[item] = struct{}{}
				result = append(result, item)
			}
		}
		for _, member := range group.Members {
			inst := AdditionalInstance{OriginalID: member.Ref.ItemID, ServerID: member.Ref.ServerID}
			if _, dup := seen[inst]; !dup {
				seen[inst] = struct{}{}
				result = append(result, inst)
			}
		}
		return result
	}
	result := make([]AdditionalInstance, 0, total)
	if total > 8 {
		seen := make(map[AdditionalInstance]struct{}, total)
		for _, item := range group.LegacyItems {
			if _, ok := seen[item]; !ok {
				seen[item] = struct{}{}
				result = append(result, item)
			}
		}
		for _, member := range group.Members {
			inst := AdditionalInstance{OriginalID: member.Ref.ItemID, ServerID: member.Ref.ServerID}
			if _, ok := seen[inst]; !ok {
				seen[inst] = struct{}{}
				result = append(result, inst)
			}
		}
		return result
	}
	for _, item := range group.LegacyItems {
		result = appendIfMissing(result, item)
	}
	for _, member := range group.Members {
		result = appendIfMissing(result, AdditionalInstance{OriginalID: member.Ref.ItemID, ServerID: member.Ref.ServerID})
	}
	return result
}

func (s *IDStore) projectMergeGroupLocked(group *mergeStoredGroup) {
	s.projectMergeGroupInstancesLocked(group, mergeGroupInstances(group))
}

func (s *IDStore) projectMergeGroupInstancesLocked(group *mergeStoredGroup, instances []AdditionalInstance) {
	for _, id := range append([]string{group.VirtualID}, group.Aliases...) {
		if len(instances) == 0 {
			delete(s.virtualToOriginal, id)
			continue
		}
		s.virtualToOriginal[id] = &idEntry{OriginalID: instances[0].OriginalID, ServerID: instances[0].ServerID,
			OtherInstances: append([]AdditionalInstance(nil), instances[1:]...)}
	}
}

// ResolveMergeGroup returns a detached precise snapshot. Old maps without a
// sidecar remain legacy, and are never implicitly converted to strict policy.
func (s *IDStore) ResolveMergeGroup(id string) *mergeStoredGroup {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if group := s.storedMergeGroupLocked(id); group != nil {
		return cloneMergeGroup(group)
	}
	if entry := s.virtualToOriginal[id]; entry != nil {
		return &mergeStoredGroup{VirtualID: id, Policy: mergePolicyLegacy,
			LegacyItems: append([]AdditionalInstance{{OriginalID: entry.OriginalID, ServerID: entry.ServerID}}, entry.OtherInstances...)}
	}
	return nil
}

func (s *IDStore) ResolveMergeMember(serverID, itemID, sourceID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if id := s.mergeState.Owners[mergeMemberKey{serverID, itemID, sourceID}]; id != "" {
		return id
	}
	// Only historical WHOLE items fall back here. Precise groups do not appear
	// in originalToVirtual, including their projected raw routing locators.
	id := s.legacyMergeOwnerForItemLocked(serverID, itemID)
	if !legacyMergeSourceAllowed(s.storedMergeGroupLocked(id), mergeMemberKey{serverID, itemID, sourceID}) {
		return ""
	}
	return id
}

// Return every precise identity for a source-qualified raw item, rather than
// silently selecting one when it has multiple incompatible versions.
func (s *IDStore) MergeGroupsForItem(serverID, itemID string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ids := make(map[string]bool)
	for id := range s.mergeState.Items[mergeItemKey{serverID, itemID}] {
		ids[id] = true
	}
	if id := s.legacyMergeOwnerForItemLocked(serverID, itemID); id != "" {
		ids[id] = true
	}
	result := make([]string, 0, len(ids))
	for id := range ids {
		result = append(result, id)
	}
	sort.Strings(result)
	return result
}

// MergeStateIDs provides canonical plus client-held aliases for Phase3's state
// read/write integration. This store does not migrate or erase watch rows.
func (s *IDStore) MergeStateIDs(id string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if group := s.storedMergeGroupLocked(id); group != nil {
		return append([]string{group.VirtualID}, group.Aliases...)
	}
	if s.virtualToOriginal[id] != nil {
		return []string{id}
	}
	return nil
}

func (s *IDStore) mergeStoreReadyLocked() error {
	if s.closed || s.db == nil || !s.persistent {
		return errMergeStoreUnavailable
	}
	return nil
}

func (s *IDStore) sourceAllowedForMergeLocked(server string) bool {
	return strings.TrimSpace(server) != "" && (s.configuredSources == nil || s.configuredSources[server])
}

func mergeMemberFromCandidate(candidate mergeCandidate, sourceID string) (mergeStoredMember, error) {
	base := mergeStoredMember{Identity: candidate.Identity, Parent: candidate.Parent, Season: candidate.Season, Episode: candidate.Episode,
		Ref: mergeVersionRef{ServerID: candidate.ServerID, ItemID: candidate.ItemID, SourceIndex: -1}}
	switch candidate.Identity.Type {
	case "Series", "Season":
		if sourceID != "" {
			return base, errors.New("nonplayable identity cannot bind a media source")
		}
	case "Movie", "Episode":
		if sourceID == "" {
			break // Identity anchor; never a concrete playable route.
		}
		found := false
		for _, version := range candidate.Versions {
			if version.Ref.MediaSourceID != sourceID {
				continue
			}
			if found || version.Blocked != "" || version.Ref.SourceIndex < 0 || version.Ref.SourceIndex >= len(candidate.Versions) || version.Ref.ServerID != candidate.ServerID || version.Ref.ItemID != candidate.ItemID {
				return base, errors.New("ambiguous or unbound playback version")
			}
			found = true
			base.Ref, base.Runtime, base.RuntimeOrigin = version.Ref, version.Runtime, version.RuntimeOrigin
		}
		if !found {
			return base, errors.New("playback version is absent")
		}
	default:
		return base, errors.New("unsupported merge media type")
	}
	if strings.TrimSpace(base.Ref.ServerID) == "" || strings.TrimSpace(base.Ref.ItemID) == "" {
		return base, errors.New("unqualified member")
	}
	return base, nil
}

func (s *IDStore) legacyMergeGroupLocked(id, kind string) *mergeStoredGroup {
	if group := s.storedMergeGroupLocked(id); group != nil {
		return cloneMergeGroup(group)
	}
	entry := s.virtualToOriginal[id]
	if entry == nil {
		return nil
	}
	return &mergeStoredGroup{VirtualID: id, MediaType: kind, Policy: mergePolicyLegacy,
		LegacyItems: append([]AdditionalInstance{{OriginalID: entry.OriginalID, ServerID: entry.ServerID}}, entry.OtherInstances...)}
}

// Historical composite indices are only hints: verify the actual source/item
// locator before inheriting their whole-item compatibility scope.
func (s *IDStore) legacyMergeOwnerForItemLocked(serverID, itemID string) string {
	id := s.canonicalMergeIDLocked(s.originalToVirtual[compositeKey(itemID, serverID)])
	if group := s.storedMergeGroupLocked(id); group != nil {
		for _, item := range group.LegacyItems {
			if item.ServerID == serverID && item.OriginalID == itemID {
				return id
			}
		}
		return ""
	}
	if entry := s.virtualToOriginal[id]; entry != nil {
		if entry.ServerID == serverID && entry.OriginalID == itemID {
			return id
		}
		for _, item := range entry.OtherInstances {
			if item.ServerID == serverID && item.OriginalID == itemID {
				return id
			}
		}
	}
	return ""
}

func (s *IDStore) mergeOwnerLocked(member mergeStoredMember) string {
	if owner := s.mergeState.Owners[mergeRefKey(member.Ref)]; owner != "" {
		return owner
	}
	id := s.legacyMergeOwnerForItemLocked(member.Ref.ServerID, member.Ref.ItemID)
	if !legacyMergeSourceAllowed(s.storedMergeGroupLocked(id), mergeRefKey(member.Ref)) {
		return ""
	}
	return id
}

func legacyMergeSourceAllowed(group *mergeStoredGroup, key mergeMemberKey) bool {
	if group == nil || key.SourceID == "" {
		return true
	}
	for _, capture := range group.LegacyVersions {
		if capture.ServerID == key.ServerID && capture.ItemID == key.ItemID {
			return containsString(capture.SourceIDs, key.SourceID)
		}
	}
	return true // historical item scope, until a COMPLETE first observation
}

// First complete observation records the old item's existing version scope.
// Later additions are not silently absorbed by its preserved whole-item locator.
// No startup/upstream scan is performed and incomplete lists cannot freeze it.
func (s *IDStore) CaptureLegacyMergeVersions(candidate mergeCandidate) (bool, error) {
	if !candidate.SourcesComplete || (candidate.Identity.Type != "Movie" && candidate.Identity.Type != "Episode") {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.mergeStoreReadyLocked(); err != nil {
		return false, err
	}
	if !s.sourceAllowedForMergeLocked(candidate.ServerID) {
		return false, errors.New("merge source is not configured")
	}
	id := s.legacyMergeOwnerForItemLocked(candidate.ServerID, candidate.ItemID)
	if id == "" {
		return false, nil
	}
	group := s.legacyMergeGroupLocked(id, candidate.Identity.Type)
	if group == nil || group.Policy != mergePolicyLegacy || group.MediaType != candidate.Identity.Type {
		return false, nil
	}
	for _, capture := range group.LegacyVersions {
		if capture.ServerID == candidate.ServerID && capture.ItemID == candidate.ItemID {
			return true, nil
		}
	}
	capture := mergeLegacyVersions{ServerID: candidate.ServerID, ItemID: candidate.ItemID}
	for _, version := range candidate.Versions {
		if version.Ref.ServerID != candidate.ServerID || version.Ref.ItemID != candidate.ItemID ||
			strings.TrimSpace(version.Ref.MediaSourceID) == "" || containsString(capture.SourceIDs, version.Ref.MediaSourceID) {
			return false, errors.New("legacy version list is ambiguous")
		}
		capture.SourceIDs = append(capture.SourceIDs, version.Ref.MediaSourceID)
	}
	if len(capture.SourceIDs) == 0 {
		return false, nil
	}
	group.LegacyVersions = append(group.LegacyVersions, capture)
	if err := s.db.withWriteTx(func() error { return s.writeMergeGroupSQL(group, nil) }); err != nil {
		return false, err
	}
	s.publishMergeGroupLocked(group, nil)
	return true, nil
}

func (s *IDStore) nextMergeIDLocked() string {
	for {
		id := randomHex(16)
		if s.virtualToOriginal[id] == nil && s.mergeState.Groups[id] == nil && s.mergeState.Aliases[id] == "" {
			return id
		}
	}
}

// RegisterMergeCandidate validates the requested route, then retains all known versions.
func (s *IDStore) RegisterMergeCandidate(candidate mergeCandidate, sourceID string) (string, error) {
	if _, err := mergeMemberFromCandidate(candidate, sourceID); err != nil {
		return "", err
	}
	return s.RegisterMergeItem(candidate, "")
}

// A confirmed parent comes from persisted source-qualified membership, not a
// caller-supplied group string. Existing parent relations survive metadata edits.
func (s *IDStore) sameMergeParentLocked(a, b *mergeSeriesEvidence) bool {
	if a == nil || b == nil || a.Identity.Type != "Series" || b.Identity.Type != "Series" {
		return false
	}
	owner := func(parent *mergeSeriesEvidence) string {
		if id := s.mergeState.Owners[mergeMemberKey{parent.ServerID, parent.SeriesID, ""}]; id != "" {
			if group := s.mergeState.Groups[id]; group != nil && group.MediaType == "Series" {
				return id
			}
			return ""
		}
		id := s.legacyMergeOwnerForItemLocked(parent.ServerID, parent.SeriesID)
		if group := s.storedMergeGroupLocked(id); group != nil && group.MediaType != "Series" {
			return ""
		}
		return id
	}
	left, right := owner(a), owner(b)
	return left != "" && left == right
}

func (s *IDStore) AssociateMergePair(a, b mergeCandidate, sourceA, sourceB, target string) (string, error) {
	return s.associateMergeItems(a, b, sourceA, sourceB, target)
}

func mergeGroupHasMember(group *mergeStoredGroup, key mergeMemberKey) bool {
	for _, member := range group.Members {
		if mergeRefKey(member.Ref) == key {
			return true
		}
	}
	return false
}

// All writes here run under the existing connection transaction lock. Do not
// call any public store or publish memory inside this callback.
func (s *IDStore) writeMergeGroupSQL(group *mergeStoredGroup, absorbed []string) error {
	for _, id := range append(append([]string(nil), absorbed...), group.VirtualID) {
		for _, query := range []string{
			`DELETE FROM media_merge_members WHERE virtual_id = ?`,
			`DELETE FROM media_merge_aliases WHERE virtual_id = ?`,
			`DELETE FROM media_merge_groups WHERE virtual_id = ?`,
		} {
			if err := s.db.execParams(query, id); err != nil {
				return err
			}
		}
	}
	data, err := json.Marshal(group)
	if err != nil {
		return err
	}
	if err := s.db.execParams(`INSERT INTO media_merge_groups(virtual_id, snapshot) VALUES(?, ?)`, group.VirtualID, string(data)); err != nil {
		return err
	}
	for _, member := range group.Members {
		if err := s.db.execParams(`INSERT INTO media_merge_members(server_id, item_id, source_id, virtual_id) VALUES(?, ?, ?, ?)`,
			member.Ref.ServerID, member.Ref.ItemID, member.Ref.MediaSourceID, group.VirtualID); err != nil {
			return err
		}
	}
	for _, alias := range group.Aliases {
		if err := s.db.execParams(`INSERT INTO media_merge_aliases(alias_id, virtual_id) VALUES(?, ?)`, alias, group.VirtualID); err != nil {
			return err
		}
	}
	instances := mergeGroupInstances(group)
	if len(instances) == 0 {
		return errors.New("merge group has no routing locator")
	}
	for _, id := range append([]string{group.VirtualID}, group.Aliases...) {
		if err := s.db.execParams(`INSERT INTO id_mappings(virtual_id, original_id, server_id) VALUES(?, ?, ?)
 ON CONFLICT(virtual_id) DO UPDATE SET original_id=excluded.original_id, server_id=excluded.server_id`,
			id, instances[0].OriginalID, instances[0].ServerID); err != nil {
			return err
		}
		if err := s.db.execParams(`DELETE FROM id_additional_instances WHERE virtual_id = ?`, id); err != nil {
			return err
		}
		for _, instance := range instances[1:] {
			if err := s.db.execParams(`INSERT INTO id_additional_instances(virtual_id, original_id, server_id) VALUES(?, ?, ?)`,
				id, instance.OriginalID, instance.ServerID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *IDStore) publishMergeGroupLocked(group *mergeStoredGroup, absorbed []string) {
	s.publishMergeGroupInstancesLocked(group, absorbed, mergeGroupInstances(group))
}

func (s *IDStore) publishMergeGroupInstancesLocked(group *mergeStoredGroup, absorbed []string, instances []AdditionalInstance) {
	for _, id := range append([]string{group.VirtualID}, absorbed...) {
		delete(s.mergeState.RoutingMismatch, id)
		delete(s.mergeState.RoutingMismatchSources, id)
		if old := s.mergeState.Groups[id]; old != nil {
			removeMergeGroupWorkIndex(&s.mergeState, old)
			for _, member := range old.Members {
				key := mergeRefKey(member.Ref)
				delete(s.mergeState.Owners, key)
				item := mergeItemKey{key.ServerID, key.ItemID}
				delete(s.mergeState.Items[item], id)
				if len(s.mergeState.Items[item]) == 0 {
					delete(s.mergeState.Items, item)
				}
			}
		}
	}
	for _, id := range absorbed {
		delete(s.mergeState.Groups, id)
		if absorbedTags := s.primaryPosterTags[id]; len(absorbedTags) > 0 {
			tags := s.primaryPosterTags[group.VirtualID]
			if tags == nil {
				tags = make(map[string]string, len(absorbedTags))
				s.primaryPosterTags[group.VirtualID] = tags
			}
			for server, tag := range absorbedTags {
				if _, observed := tags[server]; !observed {
					tags[server] = tag
				}
			}
			delete(s.primaryPosterTags, id)
		}
	}
	copy := cloneMergeGroup(group)
	s.mergeState.Groups[copy.VirtualID] = copy
	addMergeGroupWorkIndex(&s.mergeState, copy)
	for _, member := range copy.Members {
		key := mergeRefKey(member.Ref)
		itemKey := mergeItemKey{key.ServerID, key.ItemID}
		if s.mergeState.Items[itemKey] == nil {
			s.mergeState.Items[itemKey] = map[string]bool{}
		}
		delete(s.mergeState.Items[itemKey], s.mergeState.Owners[key])
		s.mergeState.Items[itemKey][copy.VirtualID] = true
		s.mergeState.Owners[key] = copy.VirtualID
	}
	for _, alias := range copy.Aliases {
		s.mergeState.Aliases[alias] = copy.VirtualID
	}
	s.projectMergeGroupInstancesLocked(copy, instances)
	// Exact members have no unqualified raw index; legacy indices are unchanged.
	// Full rebuilding is needed only at load/removal, not per discovered version.
}

// A deletion plan changes only snapshots touched by this source. It is written
// inside the SAME lifecycle transaction as mappings/watch cleanup, then loaded
// or published only after that transaction succeeds.
func (s *IDStore) planMergeSourceRemovalLocked(serverID string, allowed map[string]bool) []*mergeStoredGroup {
	var changes []*mergeStoredGroup
	for _, existing := range s.mergeState.Groups {
		touched := false
		for _, member := range existing.Members {
			if member.Ref.ServerID == serverID {
				touched = true
				break
			}
		}
		if !touched {
			for _, capture := range existing.LegacyVersions {
				if capture.ServerID == serverID {
					touched = true
					break
				}
			}
		}
		if !touched {
			for _, item := range existing.LegacyItems {
				if item.ServerID == serverID {
					touched = true
					break
				}
			}
		}
		if !touched && s.mergeState.RoutingMismatchSources[existing.VirtualID][serverID] {
			touched = true
		}
		if !touched {
			continue
		}
		group := cloneMergeGroup(existing)
		keep := func(server string) bool {
			if server == serverID {
				return false
			}
			return allowed == nil || allowed[server]
		}
		group.Members = nil
		for _, member := range existing.Members {
			if keep(member.Ref.ServerID) {
				group.Members = append(group.Members, member)
			}
		}
		group.LegacyItems = nil
		group.LegacyVersions = nil
		for _, capture := range existing.LegacyVersions {
			if keep(capture.ServerID) {
				group.LegacyVersions = append(group.LegacyVersions, capture)
			}
		}
		for _, item := range existing.LegacyItems {
			if keep(item.ServerID) {
				group.LegacyItems = append(group.LegacyItems, item)
			}
		}
		changes = append(changes, group)
	}
	return changes
}

func (s *IDStore) writeMergeRemovalSQL(changes []*mergeStoredGroup) error {
	return s.writeMergeRemovalForSourceSQL(changes, "", nil)
}

func (s *IDStore) writeMergeRemovalForSourceSQL(changes []*mergeStoredGroup, removedServerID string, allowed map[string]bool) error {
	if len(changes) == 0 {
		return nil
	}
	if removedServerID != "" {
		if err := s.db.execParams(`DELETE FROM media_merge_members WHERE server_id = ?`, removedServerID); err != nil {
			return err
		}
	}

	var (
		updGroupStmt      *sqliteStmt
		delMembersStmt    *sqliteStmt
		delAliasesStmt    *sqliteStmt
		delGroupStmt      *sqliteStmt
		insGroupStmt      *sqliteStmt
		insMemberStmt     *sqliteStmt
		insAliasStmt      *sqliteStmt
		upsertMappingStmt *sqliteStmt
		delAddStmt        *sqliteStmt
		insAddStmt        *sqliteStmt
	)
	finalizeAll := func() {
		for _, stmt := range []*sqliteStmt{
			updGroupStmt,
			delMembersStmt,
			delAliasesStmt,
			delGroupStmt,
			insGroupStmt,
			insMemberStmt,
			insAliasStmt,
			upsertMappingStmt,
			delAddStmt,
			insAddStmt,
		} {
			if stmt != nil {
				stmt.finalize()
			}
		}
	}
	defer finalizeAll()

	prepareOnce := func(slot **sqliteStmt, query string) (*sqliteStmt, error) {
		if *slot != nil {
			return *slot, nil
		}
		stmt, err := s.db.prepare(query)
		if err != nil {
			return nil, err
		}
		*slot = stmt
		return stmt, nil
	}
	execStmt := func(slot **sqliteStmt, query string, args ...any) error {
		stmt, err := prepareOnce(slot, query)
		if err != nil {
			return err
		}
		return execPreparedStmt(stmt, args...)
	}

	writeRouting := func(group *mergeStoredGroup, instances []AdditionalInstance) error {
		if len(instances) == 0 {
			return errors.New("merge group has no routing locator")
		}
		for _, id := range append([]string{group.VirtualID}, group.Aliases...) {
			if err := execStmt(&upsertMappingStmt, `INSERT INTO id_mappings(virtual_id, original_id, server_id) VALUES(?, ?, ?)
 ON CONFLICT(virtual_id) DO UPDATE SET original_id=excluded.original_id, server_id=excluded.server_id`,
				id, instances[0].OriginalID, instances[0].ServerID); err != nil {
				return err
			}
			if err := execStmt(&delAddStmt, `DELETE FROM id_additional_instances WHERE virtual_id = ?`, id); err != nil {
				return err
			}
			for _, instance := range instances[1:] {
				if err := execStmt(&insAddStmt, `INSERT INTO id_additional_instances(virtual_id, original_id, server_id) VALUES(?, ?, ?)`,
					id, instance.OriginalID, instance.ServerID); err != nil {
					return err
				}
			}
		}
		return nil
	}

	var removedIDs []string
	for _, group := range changes {
		newInstances := mergeGroupInstances(group)
		if len(newInstances) == 0 {
			removedIDs = append(removedIDs, group.VirtualID)
			continue
		}

		old := s.mergeState.Groups[group.VirtualID]
		useFastPath := false
		if removedServerID != "" && old != nil && !s.mergeState.RoutingMismatch[group.VirtualID] {
			extraSourceRemoved := false
			if allowed != nil {
				for _, member := range old.Members {
					if member.Ref.ServerID != removedServerID && !allowed[member.Ref.ServerID] {
						extraSourceRemoved = true
						break
					}
				}
				if !extraSourceRemoved {
					for _, item := range old.LegacyItems {
						if item.ServerID != removedServerID && !allowed[item.ServerID] {
							extraSourceRemoved = true
							break
						}
					}
				}
				if !extraSourceRemoved {
					for _, capture := range old.LegacyVersions {
						if capture.ServerID != removedServerID && !allowed[capture.ServerID] {
							extraSourceRemoved = true
							break
						}
					}
				}
			}
			useFastPath = !extraSourceRemoved
		}

		data, err := json.Marshal(group)
		if err != nil {
			return err
		}

		if useFastPath {
			if err := execStmt(&updGroupStmt, `UPDATE media_merge_groups SET snapshot = ? WHERE virtual_id = ?`,
				string(data), group.VirtualID); err != nil {
				return err
			}
			oldInstances := mergeGroupInstances(old)
			if len(oldInstances) == 0 || oldInstances[0] != newInstances[0] {
				if err := writeRouting(group, newInstances); err != nil {
					return err
				}
			}
			continue
		}

		if err := execStmt(&delMembersStmt, `DELETE FROM media_merge_members WHERE virtual_id = ?`, group.VirtualID); err != nil {
			return err
		}
		if err := execStmt(&delAliasesStmt, `DELETE FROM media_merge_aliases WHERE virtual_id = ?`, group.VirtualID); err != nil {
			return err
		}
		if err := execStmt(&delGroupStmt, `DELETE FROM media_merge_groups WHERE virtual_id = ?`, group.VirtualID); err != nil {
			return err
		}
		if err := execStmt(&insGroupStmt, `INSERT INTO media_merge_groups(virtual_id, snapshot) VALUES(?, ?)`,
			group.VirtualID, string(data)); err != nil {
			return err
		}
		for _, member := range group.Members {
			if err := execStmt(&insMemberStmt, `INSERT INTO media_merge_members(server_id, item_id, source_id, virtual_id) VALUES(?, ?, ?, ?)`,
				member.Ref.ServerID, member.Ref.ItemID, member.Ref.MediaSourceID, group.VirtualID); err != nil {
				return err
			}
		}
		for _, alias := range group.Aliases {
			if err := execStmt(&insAliasStmt, `INSERT INTO media_merge_aliases(alias_id, virtual_id) VALUES(?, ?)`,
				alias, group.VirtualID); err != nil {
				return err
			}
		}
		if err := writeRouting(group, newInstances); err != nil {
			return err
		}
	}
	if len(removedIDs) == 0 {
		return nil
	}
	for _, query := range []string{
		`DELETE FROM media_merge_members WHERE virtual_id IN ({ids})`,
		`DELETE FROM media_merge_aliases WHERE virtual_id IN ({ids})`,
		`DELETE FROM media_merge_groups WHERE virtual_id IN ({ids})`,
	} {
		if err := execLifecycleIDBatches(s.db, removedIDs, query, 1); err != nil {
			return err
		}
	}
	return nil
}

func (s *IDStore) publishMergeRemovalLocked(changes []*mergeStoredGroup) {
	for _, group := range changes {
		old := s.mergeState.Groups[group.VirtualID]
		if old == nil {
			delete(s.mergeState.RoutingMismatch, group.VirtualID)
			delete(s.mergeState.RoutingMismatchSources, group.VirtualID)
			continue
		}
		removeMergeGroupWorkIndex(&s.mergeState, old)
		for _, member := range old.Members {
			key := mergeRefKey(member.Ref)
			delete(s.mergeState.Owners, key)
			itemKey := mergeItemKey{key.ServerID, key.ItemID}
			delete(s.mergeState.Items[itemKey], old.VirtualID)
			if len(s.mergeState.Items[itemKey]) == 0 {
				delete(s.mergeState.Items, itemKey)
			}
		}
		for _, alias := range old.Aliases {
			delete(s.mergeState.Aliases, alias)
		}
		delete(s.mergeState.Groups, old.VirtualID)
		delete(s.mergeState.RoutingMismatch, old.VirtualID)
		delete(s.mergeState.RoutingMismatchSources, old.VirtualID)
		if instances := mergeGroupInstances(group); len(instances) != 0 {
			s.publishMergeGroupInstancesLocked(group, nil, instances)
		}
	}
	s.rebuildIndexesLocked()
}
