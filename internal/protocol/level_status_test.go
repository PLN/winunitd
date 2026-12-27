package protocol

import (
	"encoding/json"
	"reflect"
	"testing"
)

// A client from before levels reads a status with them: every field it knows
// has the name, the shape and the value it had, and the additions are fields of
// their own.
func TestLevelFieldsLeaveTheOldStatusAlone(t *testing.T) {
	// The reply of a 0.6.5 system manager.
	const old = `{"machine":{"state":"running","unitDirectory":"C:\\ProgramData\\winunitd\\units","unitsLoaded":3,"unitsActive":2,"unitsFailed":0,"timersLoaded":1,
		"userManagers":1,"lingering":1,"lingerState":"ready","userAdmissionError":"bad file",
		"userRecovery":[{"instanceId":"h-2","sid":"S-1-5-21-1-2-3-1002","state":"waiting","nextAttemptAt":"2026-12-27T13:03:00Z","error":"no logon"}],
		"userInstances":[{"instanceId":"h-1","admissionRevision":1,"lingerRevision":2,"sid":"S-1-5-21-1-2-3-1001","mode":"headless-s4u","sessionId":0,"pid":5092,"state":"running","interactiveSessions":1}]}}`
	const oldUnit = `{"unit":{"name":"app.service","kind":"service","loadState":"loaded","activeState":"active","enabled":true,"mainPid":7,
		"user":"EXAMPLE\\alice","userSid":"S-1-5-21-1-2-3-1001","userLogon":"session","userSession":2,"invocationId":"9a"}}`
	const oldUserHost = `{"hostId":"h","state":"running","admissionRevision":1,"lingerRevision":2,"sessionEpoch":3,"nativeWork":0,"pendingTokenCleanup":0,"lingering":1,
		"instances":[],"recovery":[],"sessions":[{"sessionId":2,"sid":"S-1-5-21-1-2-3-1001"}]}`

	full, session := true, uint32(0)
	levels := []AccountLevels{{SID: "S-1-5-21-1-2-3-1001", Levels: map[Level]LevelStatus{LevelBackground: {State: LevelStateRunning, FullRights: &full, LogonSession: &session}}}}

	var system StatusResult
	mustDecode(t, old, &system)
	m := system.Machine
	m.UserLevels, m.UserLevelsError = levels, "bad file"
	m.Level, m.InstanceID, m.ManagerLogon, m.ManagerLogonSession, m.FullRights = LevelBackground, "5f0c", LevelLogonS4U, &session, &full
	checkAdditions(t, old, system, "machine", "userLevels", "userLevelsError", "level", "instanceId", "managerLogon", "managerLogonSession", "fullRights")

	var unit StatusResult
	mustDecode(t, oldUnit, &unit)
	unit.Unit.Level, unit.Unit.InstanceID = LevelBackground, "5f0c"
	checkAdditions(t, oldUnit, unit, "unit", "level", "instanceId")

	var host UserHostSnapshot
	mustDecode(t, oldUserHost, &host)
	host.UserLevels = levels
	checkAdditions(t, `{"userHost":`+oldUserHost+`}`, snapshotUserHost{&host}, "userHost", "userLevels")
}

// snapshotUserHost is the user-host part of a snapshot.
type snapshotUserHost struct {
	UserHost *UserHostSnapshot `json:"userHost"`
}

func mustDecode(t *testing.T, text string, into any) {
	t.Helper()
	if err := json.Unmarshal([]byte(text), into); err != nil {
		t.Fatal(err)
	}
}

// checkAdditions checks that value has the added fields in its object part and
// is otherwise the old text.
func checkAdditions(t *testing.T, old string, value any, part string, added ...string) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var got, want map[string]map[string]any
	mustDecode(t, string(data), &got)
	mustDecode(t, old, &want)
	for _, field := range added {
		if _, ok := got[part][field]; !ok {
			t.Errorf("%s lacks %s: %s", part, field, data)
		}
		delete(got[part], field)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s changed for an older client:\n%v\nwas\n%v", part, got, want)
	}
}
