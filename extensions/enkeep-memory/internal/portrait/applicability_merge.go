package portrait

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	ApplicabilityMergeOff        = "off"
	ApplicabilityMergeShadow     = "shadow"
	ApplicabilityMergeOn         = "on"
	ApplicabilityMergeEnv        = "ENKEEP_APPLICABILITY_MERGE"
	ApplicabilityMergeShadowFile = "applicability-merge-shadow.json"
)

func resolveApplicabilityMerge(configured string) string {
	raw := strings.TrimSpace(os.Getenv(ApplicabilityMergeEnv))
	if raw == "" {
		raw = strings.TrimSpace(configured)
	}
	switch strings.ToLower(raw) {
	case ApplicabilityMergeShadow:
		return ApplicabilityMergeShadow
	case ApplicabilityMergeOn:
		return ApplicabilityMergeOn
	default:
		return ApplicabilityMergeOff
	}
}

// PortraitShadowDiff records sanitized guardrail OriginSpace retention counts
// under applicability_merge=shadow.
type PortraitShadowDiff struct {
	UpdatedAt                string `json:"updated_at,omitempty"`
	GuardrailOriginPreserved int    `json:"guardrail_origin_preserved"`
}

func updatePortraitShadowDiff(dir string, now time.Time, delta int) {
	if strings.TrimSpace(dir) == "" || delta <= 0 {
		return
	}
	path := filepath.Join(dir, ApplicabilityMergeShadowFile)
	root := map[string]json.RawMessage{}
	if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, &root)
	}
	var cur PortraitShadowDiff
	if sec, ok := root["portrait"]; ok && len(sec) > 0 {
		_ = json.Unmarshal(sec, &cur)
	}
	cur.GuardrailOriginPreserved += delta
	ts := now.UTC().Format(time.RFC3339)
	cur.UpdatedAt = ts
	if curBytes, err := json.Marshal(cur); err == nil {
		root["portrait"] = curBytes
	}
	if tsBytes, err := json.Marshal(ts); err == nil {
		root["updated_at"] = tsBytes
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return
	}
	out = append(out, '\n')
	_ = writePortraitFileAtomic0600(path, out)
}

func writePortraitFileAtomic0600(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".applicability-merge-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
