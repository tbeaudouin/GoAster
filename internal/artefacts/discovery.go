package artefacts

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// Discover reads only metadata. The workflow and authentication guidance are
// loaded on demand, so changes to user-owned skills take effect without a
// rebuild. Existing user-owned AUTH.md files can retain legacy authorization
// requirements; they are loaded unchanged and are not migrated automatically.
func Discover() (string, error) {
	root, err := Root()
	if err != nil {
		return "", err
	}
	return discoverAt(root)
}

func discoverAt(root string) (string, error) {
	dir := filepath.Join(root, "skills")
	rootInfo, rootErr := os.Lstat(root)
	if errors.Is(rootErr, os.ErrNotExist) {
		return "", nil
	}
	if rootErr != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("artefacts directory is unavailable or not a real directory: %s", root)
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("skills directory is unavailable or not a real directory: %s", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("read skills directory: %w", err)
	}
	var descriptions []string
	metadataBytes := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			if entry.Type()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("skill entry must not be a symbolic link: %s", entry.Name())
			}
			continue
		}
		name := entry.Name()
		if !validName(name) {
			return "", fmt.Errorf("invalid skill directory name: %s", name)
		}
		metadata, err := readSkillFile(filepath.Join(dir, name, "META.md"), metadataLimit)
		if err != nil {
			return "", fmt.Errorf("read %s metadata: %w", name, err)
		}
		metadataBytes += len(metadata)
		if metadataBytes > 1<<20 {
			return "", fmt.Errorf("runtime skill metadata exceeds size limit")
		}
		if err := validateMetadata(name, metadata); err != nil {
			return "", err
		}
		// Check the other files exist and are safe without reading their text.
		for _, filename := range []string{"SKILL.md", "AUTH.md"} {
			limit := int64(skillLimit)
			if filename == "AUTH.md" {
				limit = metadataLimit
			}
			if err := checkSkillFile(filepath.Join(dir, name, filename), limit); err != nil {
				return "", fmt.Errorf("inspect %s %s: %w", name, filename, err)
			}
		}
		descriptions = append(descriptions, strings.TrimSpace(string(metadata)))
	}
	return strings.Join(descriptions, "\n\n"), nil
}

// ErrSkillNotFound indicates that a valid skill name is not installed.
var ErrSkillNotFound = errors.New("skill not found")

// Load returns the authentication guidance, any legacy authorization guidance,
// and workflow for a skill. It returns ErrSkillNotFound if the skill is not installed.
func Load(name string) (string, error) {
	root, err := Root()
	if err != nil {
		return "", err
	}
	return loadAt(root, name)
}

func loadAt(root, name string) (string, error) {
	if !validName(name) {
		return "", fmt.Errorf("invalid skill name")
	}
	base := filepath.Join(root, "skills")
	for _, dir := range []string{root, base, filepath.Join(base, name)} {
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return "", ErrSkillNotFound
		}
		if err != nil {
			return "", fmt.Errorf("inspect skill directory: %w", err)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("skill directory is not a real directory: %s", dir)
		}
	}
	metadata, err := readSkillFile(filepath.Join(base, name, "META.md"), metadataLimit)
	if err != nil {
		return "", err
	}
	if err := validateMetadata(name, metadata); err != nil {
		return "", err
	}
	authentication, err := readSkillFile(filepath.Join(base, name, "AUTH.md"), metadataLimit)
	if err != nil {
		return "", err
	}
	skill, err := readSkillFile(filepath.Join(base, name, "SKILL.md"), skillLimit)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(authentication)) == "" || strings.TrimSpace(string(skill)) == "" {
		return "", fmt.Errorf("skill %s has empty authentication guidance or workflow", name)
	}
	if !utf8.Valid(authentication) || !utf8.Valid(skill) {
		return "", fmt.Errorf("skill %s authentication guidance and workflow must be valid UTF-8", name)
	}
	return "Authentication guidance (this does not grant authorization). Existing user-owned AUTH.md files may also contain legacy authorization or safety requirements; continue honoring them until the user explicitly migrates them to SKILL.md. No automatic migration is assumed.\n\n" + string(authentication) + "\n\nSkill workflow and safety requirements:\n" + string(skill), nil
}

func checkSkillFile(path string, limit int64) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > limit || info.Size() == 0 {
		return fmt.Errorf("%s must be a nonempty regular file within the size limit", path)
	}
	return nil
}

func readSkillFile(path string, limit int64) ([]byte, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Size() > limit || before.Size() == 0 {
		return nil, fmt.Errorf("%s must be a nonempty regular file within the size limit", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	after, err := os.Lstat(path)
	if err != nil || !opened.Mode().IsRegular() || !after.Mode().IsRegular() || !os.SameFile(before, opened) || !os.SameFile(opened, after) {
		return nil, fmt.Errorf("%s changed while being opened", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s exceeds size limit", path)
	}
	return data, nil
}
