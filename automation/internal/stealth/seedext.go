package stealth

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
)

// seedExtensionKeys appends chrome.storage.local SET records to each
// extension's LevelDB log in the run copy (map extension-id -> api key).
// CapSolver's worker reads storage.local key "defaultConfig" FIRST (a
// full-shape JSON object with apiKey as its first field) and only falls
// back to legacy "\x01config". Ground truth: a CfT-written
// 000003.log contains exactly one record — key "defaultConfig" (NO \x01
// prefix), value the full default JSON (~1000 bytes). So seed that same
// shape: the worker accepts it without any migration step. The old
// "\x01config" write targeted a key the worker never reads (which is why
// runs kept hitting the login screen despite "seeded" logs).
// Record format: masked-crc32(4B LE) + len(2B LE) + type(1B FULL=1) +
// payload(seq 8B LE [raw] + count 4B LE + kind(1B put=1) + key + value,
// both varint-length-prefixed). Verified byte-for-byte against
// Chrome-written records (see ~/dev/p2141/cmd/ldb).
func seedExtensionKeys(profileCopy string, keys map[string]string) error {
	for extID, apiKey := range keys {
	// Existing profiles IGNORE the External Extensions dir (first-run
	// only) — EXCEPT the policy force-install path, which re-seeds on
	// every launch when the global policy file exists. Write it anyway
	// (belt): <copy>/External Extensions/<id>.json. Then register in
	// Preferences with files-on-disk (location 7). Secure Preferences
	// was deleted at copy time so no MAC check kills either.
	extJSONDir := filepath.Join(profileCopy, "External Extensions")
	if err := os.MkdirAll(extJSONDir, 0o755); err != nil {
		return fmt.Errorf("extension %s extdir: %w", extID, err)
	}
	extJSON := []byte("{\n  \"external_update_url\": \"https://clients2.google.com/service/update2/crx\"\n}\n")
	if err := os.WriteFile(filepath.Join(extJSONDir, extID+".json"), extJSON, 0o644); err != nil {
		return fmt.Errorf("extension %s extjson: %w", extID, err)
	}
	if err := registerExtensionPrefs(profileCopy, extID); err != nil {
		return fmt.Errorf("extension %s prefs: %w", extID, err)
	}
	dir := filepath.Join(profileCopy, "Default", "Local Extension Settings", extID)
	logPath := filepath.Join(dir, "000003.log")
	if _, err := os.Stat(logPath); err != nil {
		// Storage not created yet (worker writes its first record at
		// first launch — AFTER this copy-time seed runs). Create the
		// LevelDB dir AND the log file with just our record — Chrome
		// picks it up on launch. Our record is seq 1; the worker's
		// later first-write gets a HIGHER seq but for a DIFFERENT
		// key shape... in practice the worker's empty defaultConfig
		// record supersedes ours (verified: copy log held only the
		// worker's empty record post-launch). So: write our record
		// with a far-future seq so it always wins regardless of
		// write order. LevelDB orders by seq; Chrome compacts the
		// highest-seq PUT for the key.
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			return fmt.Errorf("extension %s storage not in copy: %w", extID, err)
		}
		if cf, cErr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY, 0o600); cErr != nil {
			return fmt.Errorf("extension %s storage not in copy: %w", extID, err)
		} else {
			cf.Close()
		}
	}
	if err := appendLevelRecordSeq(logPath, "defaultConfig", capSolverDefaultConfig(apiKey), 1<<40); err != nil {
		return fmt.Errorf("extension %s: %w", extID, err)
	}
	}
	return nil
}

// SeedExtensionKeysForTest exposes seedExtensionKeys for verification
// harnesses (writes solver keys into a scratch profile's extension LevelDB).
func SeedExtensionKeysForTest(profileCopy string, keys map[string]string) error {
	return seedExtensionKeys(profileCopy, keys)
}

// registerExtensionPrefs writes a minimal install record for the
// extension into the copy's Preferences so an existing profile picks it
// up at launch (External Extensions dir is first-run-only). The record
// mirrors a policy install: from_webstore + ack_external + active_bit,
// path relative to Default/Extensions (policy download fills files).
func registerExtensionPrefs(profileCopy, extID string) error {
	prefsPath := filepath.Join(profileCopy, "Default", "Preferences")
	raw, err := os.ReadFile(prefsPath)
	if err != nil {
		return err
	}
	var prefs map[string]any
	if err := json.Unmarshal(raw, &prefs); err != nil {
		return err
	}
	ext, _ := prefs["extensions"].(map[string]any)
	if ext == nil {
		ext = map[string]any{}
		prefs["extensions"] = ext
	}
	settings, _ := ext["settings"].(map[string]any)
	if settings == nil {
		settings = map[string]any{}
		ext["settings"] = settings
	}
	rec, _ := settings[extID].(map[string]any)
	if rec == nil {
		rec = map[string]any{}
		settings[extID] = rec
	}
	rec["active_bit"] = true
	rec["ack_external"] = true
	rec["from_webstore"] = true
	rec["creation_flags"] = 9
	// location 7 = unpacked/External (files already in the copy, no
	// download). Location 1 = internal/store (needs CRX download via
	// update_url — flaky headless). Prefer files-on-disk.
	rec["location"] = 7
	rec["path"] = extID + "/1.17.1_0"
	out, err := json.Marshal(prefs)
	if err != nil {
		return err
	}
	return os.WriteFile(prefsPath, out, 0o600)
}

// capSolverDefaultConfig returns the worker's own default storage shape
// (captured byte-adjacent from a CfT-written 000003.log) with the run's
// API key injected. Field order mirrors the worker's compiled default so
// the record is indistinguishable from one the worker wrote itself.
func capSolverDefaultConfig(apiKey string) string {
	return `{"apiKey":"` + apiKey + `","appId":"","awsDelayTime":0,"awsRepeatTimes":10,"blackUrlList":[""],"enabledForAwsCaptcha":true,"enabledForBlacklistControl":false,"enabledForCloudflare":true,"enabledForImageToText":true,"enabledForRecaptcha":true,"enabledForRecaptchaV3":true,"funCaptchaRepeatTimes":10,"hCaptchaDelayTime":0,"hCaptchaMode":"click","hCaptchaRepeatTimes":10,"hostOrIp":"","manualSolving":false,"onDetectedCallback":"onDetectedCallback","port":0,"proxyLogin":"","proxyPassword":"","proxyType":"http","reCaptcha3RepeatTimes":10,"reCaptcha3TaskType":"ReCaptchaV3TaskProxyLess","reCaptchaDelayTime":0,"reCaptchaMode":"click","reCaptchaRepeatTimes":10,"showSolveButton":true,"solvedCallback":"captchaSolvedCallback","solvedFailedCallback":"captchaSolvedFailedCallback","textCaptchaDelayTime":0,"textCaptchaModule":"common","textCaptchaRepeatTimes":10,"textCaptchaResultAttribute":"capsolver-image-to-text-result","textCaptchaSourceAttribute":"capsolver-image-to-text-source","useCapsolver":true,"useProxy":false}`
}

func appendVarint(buf []byte, n int) []byte {
	for n >= 128 {
		buf = append(buf, byte(n&127)|128)
		n >>= 7
	}
	return append(buf, byte(n))
}

func appendLevelRecord(logPath, key, value string) error {
	return appendLevelRecordSeq(logPath, key, value, 0)
}

// appendLevelRecordSeq appends a WriteBatch PUT with an explicit seq.
// wantSeq <= 0 means max(existing)+1 (normal append). A far-future seq
// (e.g. 1<<40) makes a copy-time seed unbeatable: the worker's own
// first-write lands at a low seq and LevelDB keeps the highest-seq PUT
// per key, so our keyed record survives regardless of write order.
// WriteBatch framing (verified byte-for-byte against Chrome-written
// records): seq(8 LE, raw) | count(4 LE) | kind(1B put=1) | key |
// value (both uvarint-length-prefixed). Old code wrongly packed
// seq<<8|kind into 8B and omitted count — Chrome discarded it.
func appendLevelRecordSeq(logPath, key, value string, wantSeq uint64) error {
	seq := wantSeq
	if seq == 0 {
		seq = readMaxSeq(logPath) + 1
		if seq < 1 {
			seq = 1
		}
	}
	payload := make([]byte, 12)
	binary.LittleEndian.PutUint64(payload, seq)
	binary.LittleEndian.PutUint32(payload[8:], 1)
	payload = append(payload, 1)
	payload = appendVarint(payload, len(key))
	payload = append(payload, key...)
	payload = appendVarint(payload, len(value))
	payload = append(payload, value...)
	// Masked CRC32C over type byte + payload.
	h := crc32.New(crc32.MakeTable(crc32.Castagnoli))
	h.Write([]byte{1})
	h.Write(payload)
	crc := h.Sum32()
	masked := ((crc >> 15) | (crc << 17)) + 0xa282ead8
	rec := make([]byte, 7)
	binary.LittleEndian.PutUint32(rec, masked)
	binary.LittleEndian.PutUint16(rec[4:], uint16(len(payload)))
	rec[6] = 1
	rec = append(rec, payload...)
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(rec)
	return err
}

// readMaxSeq scans the log for the highest WriteBatch sequence so the
// appended record wins. Returns 0 when the log is missing/unreadable.
func readMaxSeq(logPath string) uint64 {
	raw, err := os.ReadFile(logPath)
	if err != nil {
		return 0
	}
	var max uint64
	off := 0
	for off+7 <= len(raw) {
		n := int(binary.LittleEndian.Uint16(raw[off+4 : off+6]))
		typ := raw[off+6]
		if off+7+n > len(raw) {
			break
		}
		if typ == 1 && n >= 12 {
			if seq := binary.LittleEndian.Uint64(raw[off+7 : off+15]); seq > max {
				max = seq
			}
		}
		off += 7 + n
	}
	return max
}
