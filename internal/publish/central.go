package publish

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

var (
	centralURL   = "https://central.sonatype.com/api/v1/publisher"
	pollInterval = 10 * time.Second
	pollLimit    = 60 * time.Minute
)

// Credentials come from the environment, where a release workflow puts its secrets.
type Credentials struct{ User, Password, Key, KeyPassword string }

func CredentialsFromEnv() (Credentials, error) {
	c := Credentials{
		os.Getenv("MAVEN_CENTRAL_USERNAME"), os.Getenv("MAVEN_CENTRAL_PASSWORD"),
		os.Getenv("SIGNING_KEY"), os.Getenv("SIGNING_KEY_PASSWORD"),
	}
	if c.User == "" || c.Password == "" || c.Key == "" {
		return c, errors.New("publishing needs MAVEN_CENTRAL_USERNAME, MAVEN_CENTRAL_PASSWORD, SIGNING_KEY and SIGNING_KEY_PASSWORD in the environment")
	}
	return c, nil
}

// Upload releases a bundle and waits until it is public. A release cannot be taken back or replaced.
func Upload(bundle, name string, c Credentials, log func(string)) error {
	data, err := os.ReadFile(bundle)
	if err != nil {
		return err
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("bundle", filepath.Base(bundle))
	if err != nil {
		return err
	}
	if _, err := part.Write(data); err != nil {
		return err
	}
	if err := form.Close(); err != nil {
		return err
	}
	client := &http.Client{Timeout: 10 * time.Minute}
	post := func(path string, query url.Values, contentType string, body io.Reader) (string, error) {
		req, err := http.NewRequest(http.MethodPost, centralURL+path+"?"+query.Encode(), body)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+base64.StdEncoding.EncodeToString([]byte(c.User+":"+c.Password)))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		text, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err == nil && resp.StatusCode/100 != 2 {
			err = fmt.Errorf("Maven Central answered %s: %s", resp.Status, strings.TrimSpace(string(text)))
		}
		return strings.TrimSpace(string(text)), err
	}

	// Never sent twice: when the answer is lost, the upload may still have arrived.
	id, err := post("/upload", url.Values{"name": {name}, "publishingType": {"AUTOMATIC"}}, form.FormDataContentType(), &body)
	if err != nil {
		return fmt.Errorf("upload: %w\nLook at https://central.sonatype.com/publishing/deployments before trying again", err)
	}
	log("Uploaded as deployment " + id)
	last := ""
	for deadline := time.Now().Add(pollLimit); time.Now().Before(deadline); time.Sleep(pollInterval) {
		text, err := post("/status", url.Values{"id": {id}}, "", nil)
		if err != nil {
			log(err.Error()) // only a question, so ask again
			continue
		}
		var status struct {
			State  string          `json:"deploymentState"`
			Errors json.RawMessage `json:"errors"`
		}
		if err := json.Unmarshal([]byte(text), &status); err != nil {
			return fmt.Errorf("deployment %s: %w", id, err)
		}
		if status.State != last {
			last = status.State
			log(strings.ToLower(last))
		}
		switch status.State {
		case "PUBLISHED":
			return nil
		case "FAILED":
			return fmt.Errorf("Maven Central rejected deployment %s: %s", id, status.Errors)
		}
	}
	return fmt.Errorf("deployment %s was still %s after %s; follow it at https://central.sonatype.com/publishing/deployments", id, strings.ToLower(last), pollLimit)
}

// Key signs with GnuPG, using a home directory of its own so the user's keys are neither used nor changed.
type Key struct{ home, password string }

// NewKey imports a private key, armored or as the bare base64 of its contents.
func NewKey(key, password string) (*Key, error) {
	data := []byte(key)
	if !strings.Contains(key, "-----BEGIN") {
		var lines []string
		for l := range strings.FieldsSeq(key) {
			if !strings.HasPrefix(l, "=") { // the checksum of the armor
				lines = append(lines, l)
			}
		}
		var err error
		if data, err = base64.StdEncoding.DecodeString(strings.Join(lines, "")); err != nil {
			return nil, fmt.Errorf("SIGNING_KEY is neither an armored key nor base64: %w", err)
		}
	}
	home, err := os.MkdirTemp("/tmp", "smie-gpg-") // GnuPG's agent refuses the long paths of macOS's own directory
	if err != nil {
		return nil, err
	}
	k := &Key{home, password}
	cmd := exec.Command("gpg", "--homedir", home, "--batch", "--quiet", "--import")
	cmd.Stdin = bytes.NewReader(data)
	if out, err := cmd.CombinedOutput(); err != nil {
		k.Close()
		return nil, fmt.Errorf("import the signing key: %w\n%s", err, out)
	}
	return k, nil
}

func (k *Key) Sign(data []byte) ([]byte, error) {
	file := filepath.Join(k.home, "data")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		return nil, err
	}
	cmd := exec.Command("gpg", "--homedir", k.home, "--batch", "--quiet", "--pinentry-mode", "loopback", "--passphrase-fd", "0",
		"--armor", "--detach-sign", "--output", "-", file)
	cmd.Stdin = strings.NewReader(k.password)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	sig, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("sign: %w\n%s", err, stderr.String())
	}
	return sig, nil
}

// Close removes the key from disk.
func (k *Key) Close() {
	_ = exec.Command("gpgconf", "--homedir", k.home, "--kill", "gpg-agent").Run()
	_ = os.RemoveAll(k.home)
}
