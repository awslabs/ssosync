package cmd

import (
	"context"
	"os"
	"strings"
	"testing"

	"ssosync/internal/config"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
)

// The version line carries the goreleaser-stamped build information at info
// level, so it is in every run's log and every bug report.
func TestLogVersion_LogsStampedBuildInfoAtInfo(t *testing.T) {
	saved := []string{version, commit, date, builtBy}
	t.Cleanup(func() { version, commit, date, builtBy = saved[0], saved[1], saved[2], saved[3] })
	version, commit, date, builtBy = "2.11.0", "0123456789abcdef", "2026-01-02T03:04:05Z", "goreleaser"

	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)

	logVersion()

	entry := hook.LastEntry()
	if assert.NotNil(t, entry) {
		assert.Equal(t, log.InfoLevel, entry.Level)
		assert.Equal(t, "ssosync version", entry.Message)
		assert.Equal(t, log.Fields{
			"version": "2.11.0",
			"commit":  "0123456789abcdef",
			"date":    "2026-01-02T03:04:05Z",
			"builtBy": "goreleaser",
		}, entry.Data)
	}
}

// The real Issuer stamped by IAM Identity Center keeps the provisioning tenant
// id's original (mixed) case, and ssosync compares Issuers case-sensitively, so
// the expected IssuerArn must preserve case (issue #383).
func TestBuildIssuerArn_PreservesCase(t *testing.T) {
	got := buildIssuerArn("123456789012", "d-1234567890", "Dbv12345678-abcd-EF01-2345-6789abcdef01")
	assert.Equal(t,
		"arn:aws:identitystore::123456789012:identitystore/d-1234567890/provisioningtenant/Dbv12345678-abcd-EF01-2345-6789abcdef01",
		got)
}

// The IssuerArn account is the instance owner, not the account ssosync runs in
// (a linked or delegated administrator account), and the caller account is not
// even looked up when the owner is known (issue #383).
func TestIssuerAccountId_UsesInstanceOwner(t *testing.T) {
	called := false
	caller := func() string { called = true; return "222222222222" }

	acct, source := issuerAccountId("111111111111", caller)
	assert.Equal(t, "111111111111", acct)
	assert.Equal(t, accountSourceInstanceOwner, source)
	assert.False(t, called, "STS must not be called when the instance owner is known")
}

func TestIssuerAccountId_FallsBackToCaller(t *testing.T) {
	acct, source := issuerAccountId("", func() string { return "222222222222" })
	assert.Equal(t, "222222222222", acct)
	assert.Equal(t, accountSourceCallerIdentity, source)
}

// End to end for the ARN: running in a delegated/linked account, the expected
// IssuerArn equals the real Issuer from the issue report (management account +
// mixed-case tenant).
func TestIssuerArn_DelegatedAccountMatchesRealIssuer(t *testing.T) {
	acct, _ := issuerAccountId("111111111111", func() string { return "222222222222" })
	got := buildIssuerArn(acct, "d-1234567890", "Dbv12345678-abcd")
	assert.Equal(t, "arn:aws:identitystore::111111111111:identitystore/d-1234567890/provisioningtenant/Dbv12345678-abcd", got)
}

func TestGetIssuerId_PreservesCaseFromEndpoint(t *testing.T) {
	prev := cfg
	defer func() { cfg = prev }()
	cfg = config.New()

	for name, tc := range map[string]struct{ endpoint, want string }{
		"mixed case":     {"https://scim.eu-west-1.amazonaws.com/Dbv12345678-abcd-EF01-2345-6789abcdef01/scim/v2", "Dbv12345678-abcd-EF01-2345-6789abcdef01"},
		"trailing slash": {"https://scim.us-east-1.amazonaws.com/Abc-123/scim/v2/", "Abc-123"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg.SCIMEndpoint = tc.endpoint
			assert.Equal(t, tc.want, getIssuerId())
		})
	}
}

// The function's own resources (secrets, SSM parameters, CodePipeline) are
// read in the Lambda's region, never in the IAM Identity Center region, even on
// a warm invocation where cfg.Region still holds the Identity Center region
// from the previous run.
func TestLambdaAWSConfig_UsesFunctionRegionNotIdentityCenterRegion(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-2")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", t.TempDir()+"/none")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", t.TempDir()+"/none")

	prev := cfg
	t.Cleanup(func() { cfg = prev })
	cfg = config.New()

	for _, identityCenterRegion := range []string{"", "eu-west-1"} {
		cfg.Region = identityCenterRegion // "" cold start, "eu-west-1" warm
		awsCfg, err := lambdaAWSConfig(context.Background())
		assert.NoError(t, err)
		assert.Equal(t, "us-east-2", awsCfg.Region, "cfg.Region=%q", identityCenterRegion)
	}
}

// Keyless CLI authentication ignores the "credentials.json" default unless a
// key file was given explicitly (flag or SSOSYNC_GOOGLE_CREDENTIALS).
func TestGoogleCredentialsExplicit(t *testing.T) {
	f := rootCmd.Flags().Lookup("google-credentials")
	if f == nil {
		t.Fatal("google-credentials flag not registered")
	}
	prevChanged := f.Changed
	t.Cleanup(func() { f.Changed = prevChanged })

	f.Changed = false
	t.Setenv("SSOSYNC_GOOGLE_CREDENTIALS", "")
	assert.True(t, googleCredentialsExplicit(), "set in the environment (even empty) counts as explicit")

	t.Setenv("SSOSYNC_GOOGLE_CREDENTIALS", "x") // ensure restore, then unset for the default case
	if err := os.Unsetenv("SSOSYNC_GOOGLE_CREDENTIALS"); err != nil {
		t.Fatal(err)
	}
	assert.False(t, googleCredentialsExplicit(), "neither flag nor environment: the default")

	f.Changed = true
	assert.True(t, googleCredentialsExplicit(), "flag given")
}

// #447: v2.12.2: SCIM endpoint on the api.aws hostname gives an empty issuer id, so every record is adopted on every run
func TestGetIssuerId_ApiAwsEndpoint(t *testing.T) {
	prev := cfg
	defer func() { cfg = prev }()
	cfg = config.New()
	cfg.SCIMEndpoint = "https://scim.eu-west-1.api.aws/Hw00000000-0000-4000-8000-000000000000/scim/v2"
	assert.Equal(t, "Hw00000000-0000-4000-8000-000000000000", getIssuerId())
}

// #447: v2.12.2: SCIM endpoint on the api.aws hostname gives an empty issuer id, so every record is adopted on every run
func TestParseIssuerId(t *testing.T) {
	const id = "Hw00000000-0000-4000-8000-000000000000"
	for name, tc := range map[string]struct{ endpoint, want string }{
		"amazonaws.com":            {"https://scim.us-east-2.amazonaws.com/" + id + "/scim/v2", id},
		"api.aws":                  {"https://scim.us-east-2.api.aws/" + id + "/scim/v2", id},
		"amazonaws.com trailing /": {"https://scim.us-east-2.amazonaws.com/" + id + "/scim/v2/", id},
		"api.aws trailing /":       {"https://scim.us-east-2.api.aws/" + id + "/scim/v2/", id},
		"amazonaws.com port":       {"https://scim.eu-west-1.amazonaws.com:443/" + id + "/scim/v2", id},
		"api.aws port":             {"https://scim.eu-west-1.api.aws:443/" + id + "/scim/v2", id},
		"uppercase host":           {"HTTPS://SCIM.EU-WEST-1.API.AWS/" + id + "/scim/v2", id},
		"mixed-case tenant":        {"https://scim.eu-west-1.api.aws/hW00000000-AbCd-4000-8000-00000000000F/scim/v2", "hW00000000-AbCd-4000-8000-00000000000F"},
		"empty":                    {"", ""},
		"other host":               {"https://example.com/" + id + "/scim/v2", ""},
		"no scim label":            {"https://api.us-east-2.api.aws/" + id + "/scim/v2", ""},
		"http scheme":              {"http://scim.us-east-2.api.aws/" + id + "/scim/v2", ""},
		"suffix host":              {"https://scim.us-east-2.api.aws.evil.example/" + id + "/scim/v2", ""},
		"host in path":             {"https://evil.example/scim.us-east-2.api.aws/" + id + "/scim/v2", ""},
		"query smuggled host":      {"https://evil.example/?u=https://scim.us-east-2.amazonaws.com/" + id + "/scim/v2", ""},
		"wrong path":               {"https://scim.us-east-2.api.aws/" + id + "/other/v2", ""},
		"missing tenant":           {"https://scim.us-east-2.api.aws/scim/v2", ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseIssuerId(tc.endpoint)
			if tc.want == "" {
				assert.Error(t, err)
				assert.Empty(t, got)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// #447: v2.12.2: SCIM endpoint on the api.aws hostname gives an empty issuer id, so every record is adopted on every run
// The issuer ARN holds the tenant id and no hostname, so both forms give the same ARN.
func TestBuildIssuerArn_SameForBothHosts(t *testing.T) {
	const id = "Hw00000000-0000-4000-8000-000000000000"
	v4, err := parseIssuerId("https://scim.us-east-2.amazonaws.com/" + id + "/scim/v2")
	assert.NoError(t, err)
	v6, err := parseIssuerId("https://scim.us-east-2.api.aws/" + id + "/scim/v2")
	assert.NoError(t, err)
	assert.Equal(t, buildIssuerArn("111111111111", "d-1234567890", v4), buildIssuerArn("111111111111", "d-1234567890", v6))
	assert.Equal(t, "arn:aws:identitystore::111111111111:identitystore/d-1234567890/provisioningtenant/"+id, buildIssuerArn("111111111111", "d-1234567890", v6))
}

// #447: v2.12.2: SCIM endpoint on the api.aws hostname gives an empty issuer id, so every record is adopted on every run
// Migration: a record stored with the issuer built from one endpoint form must
// match the expected issuer built from the other form (and the same form), with
// the case-insensitive compare issuerMatches uses (#383). The classification
// itself is tested in internal (TestMigration_*).
func TestIssuerArn_MigrationBetweenEndpointForms(t *testing.T) {
	const id = "Hw00000000-0000-4000-8000-000000000000"
	forms := map[string]string{
		"amazonaws.com": "https://scim.us-east-2.amazonaws.com/" + id + "/scim/v2",
		"api.aws":       "https://scim.us-east-2.api.aws/" + id + "/scim/v2",
		"api.aws, upper-case host and lower-case tenant": "https://SCIM.US-EAST-2.API.AWS/" + strings.ToLower(id) + "/scim/v2/",
	}
	issuerFor := func(endpoint string) string {
		tenant, err := parseIssuerId(endpoint)
		assert.NoError(t, err)
		return buildIssuerArn("111111111111", "d-1234567890", tenant)
	}
	for storedName, storedEndpoint := range forms {
		for configName, configEndpoint := range forms {
			t.Run("stored "+storedName+", config "+configName, func(t *testing.T) {
				stored, expected := issuerFor(storedEndpoint), issuerFor(configEndpoint)
				assert.NotEmpty(t, stored)
				assert.False(t, strings.HasSuffix(expected, "/provisioningtenant/"))
				assert.True(t, strings.EqualFold(stored, expected))
			})
		}
	}
}
