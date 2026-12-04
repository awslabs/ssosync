// Copyright (c) 2020, Amazon.com, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package cmd ...
package cmd

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"

	"ssosync/internal"
	"ssosync/internal/config"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	aws_config "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/codepipeline"
	"github.com/aws/aws-sdk-go-v2/service/codepipeline/types"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssoadmin"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/aws-secretsmanager-caching-go/v2/secretcache"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
	builtBy = "unknown"
)

var cfg *config.Config
var awsConfig aws.Config
var codePipelineClient *codepipeline.Client

var rootCmd = &cobra.Command{
	Version: "dev",
	Use:     "ssosync",
	Short:   "SSO Sync, making AWS SSO be populated automagically",
	Long: `A command line tool to enable you to synchronise your Google
Apps (Google Workspace) users to AWS Single Sign-on (AWS SSO)
Complete documentation is available at https://github.com/awslabs/ssosync`,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		err := internal.DoSync(ctx, cfg)
		if err != nil {
			return err
		}
		return nil
	},
}

// Execute is the entry point of the command. If we are
// running inside of AWS Lambda, we use the Lambda
// execution path.
func Execute() {
	if cfg.IsLambda {
		log.Info("Executing as Lambda")
		lambda.Start(Handler)
	}

	if err := rootCmd.Execute(); err != nil {
		log.Fatal(err)
	}
}

// Handler for when executing as a lambda
func Handler(ctx context.Context, event events.CodePipelineEvent) (string, error) {
	log.Debug(event)
	err := rootCmd.Execute()

	cfg.IsLambdaRunningInCodePipeline = len(event.CodePipelineJob.ID) > 0

	if cfg.IsLambdaRunningInCodePipeline {
		log.Info("Lambda has been invoked by CodePipeline")

		if err != nil {
			// notify codepipeline and mark its job execution as Failure
			log.Fatal(errors.Wrap(err, "Notifying CodePipeline and mark its job execution as Failure").Error())
			jobID := event.CodePipelineJob.ID
			if len(jobID) == 0 {
				panic("CodePipeline Job ID is not set")
			}
			// mark the job as Failure.
			cplFailure := &codepipeline.PutJobFailureResultInput{
				JobId: aws.String(jobID),
				FailureDetails: &types.FailureDetails{
					Message: aws.String(err.Error()),
					Type:    types.FailureTypeJobFailed,
				},
			}
			_, cplErr := codePipelineClient.PutJobFailureResult(ctx, cplFailure)
			if cplErr != nil {
				log.Fatal(errors.Wrap(err, "Failed to update CodePipeline jobID status").Error())
			}
			return "Failure", err
		}

		log.Info("Notifying CodePipeline and mark its job execution as Success")
		jobID := event.CodePipelineJob.ID
		if len(jobID) == 0 {
			panic("CodePipeline Job ID is not set")
		}
		// mark the job as Success.
		cplSuccess := &codepipeline.PutJobSuccessResultInput{
			JobId: aws.String(jobID),
		}
		_, cplErr := codePipelineClient.PutJobSuccessResult(ctx, cplSuccess)
		if cplErr != nil {
			log.Fatal(errors.Wrap(err, "Failed to update CodePipeline jobID status").Error())
		}

		return "Success", nil
	}

	if err != nil {
		log.Fatal(errors.Wrap(err, "Notifying Lambda and mark this execution as Failure").Error())
		return "Failure", err
	}
	return "Success", nil
}

func init() {
	// init config
	cfg = config.New()
	cfg.IsLambda = len(os.Getenv("AWS_LAMBDA_FUNCTION_NAME")) > 0

	// initialize cobra
	cobra.OnInitialize(initConfig)
	addFlags(rootCmd, cfg)

	rootCmd.SetVersionTemplate(fmt.Sprintf("%s, commit %s, built at %s by %s\n", version, commit, date, builtBy))

	// silence on the root cmd
	rootCmd.SilenceUsage = true
	rootCmd.SilenceErrors = true
}

// initConfig reads in config file and ENV variables if set.
func initConfig() {
	// allow to read in from environment
	viper.SetEnvPrefix("ssosync")
	viper.AutomaticEnv()

	appEnvVars := []string{
		"google_admin",
		"customer_id",
		"google_credentials",
		"google_impersonate_service_account",
		"google_wif_config",
		"attribute_map_file",
		"scim_access_token",
		"scim_endpoint",
		"log_level",
		"log_format",
		"ignore_users",
		"ignore_groups",
		"include_groups",
		"user_match",
		"group_match",
		"sync_method",
		"identity_store_id",
		"dry_run",
		"precache_org_units",
		"cache_metrics",
	}

	for _, e := range appEnvVars {
		if err := viper.BindEnv(e); err != nil {
			log.Fatal(errors.Wrap(err, "cannot bind environment variable").Error())
		}
	}

	if err := viper.Unmarshal(&cfg); err != nil {
		log.Fatal(errors.Wrap(err, "cannot unmarshal config").Error())
	}

	if cfg.IsLambda {
		// Before configLambda, which logs each setting it reads.
		logVersion()
		configLambda()
	} else {
		// CLI path: resolve the attribute map from --attribute-map-file. The
		// Lambda path resolves its own value from the ATTRIBUTE_MAP env var in
		// configLambda(), mirroring how GoogleCredentials is a path for the CLI
		// but resolved contents for Lambda. (groups sync method only)
		am, err := config.LoadAttributeMapsFromFile(cfg.AttributeMapFile)
		if err != nil {
			log.Fatal(errors.Wrap(err, "cannot load attribute map file").Error())
		}
		cfg.AttributeMap = am

		// Keyless Google authentication replaces the key file: unless the key
		// file was given explicitly (flag or SSOSYNC_GOOGLE_CREDENTIALS), the
		// default "credentials.json" is not read. Giving both explicitly is
		// rejected by google.Auth.Validate.
		if cfg.GoogleImpersonateServiceAccount != "" && !googleCredentialsExplicit() {
			cfg.GoogleCredentials = ""
		}
	}

	// config logger
	logConfig(cfg)

	if !cfg.IsLambda {
		// CLI: after logConfig, so the configured log format and level apply,
		// and before the settings-derived lookups below log.
		logVersion()
	}

	// Google treats the whole email address as case-insensitive, and the Admin
	// UI stores addresses lower-cased, so a mixed-case --ignore-users entry
	// (flag, SSOSYNC_IGNORE_USERS or Lambda's IGNORE_USERS) would otherwise
	// silently stop matching; ignoreUser compares lower-cased addresses (#418).
	cfg.IgnoreUsers = config.LowerCaseAll(cfg.IgnoreUsers)

	if cfg.SyncSuspended {
		cfg.UserFilter = " isArchived=false"
	} else {
		cfg.UserFilter = " isSuspended=false isArchived=false"
	}

	if cfg.SCIMEndpoint != "" {
		cfg.Region = getRegion()
		cfg.IdentityStoreID = getIdentityStoreId()
		cfg.IssuerArn = getIssuerArn(cfg.IdentityStoreID)
	}

}

var secretCache *secretcache.Cache

func getEnvSensitive(key string, fallback string) string {
	EnvVar := getEnvStr(key, fallback)
	if a, err := arn.Parse(EnvVar); err == nil {
		switch a.Service {
		case "secretsmanager":
			return getSecretFromCache(EnvVar)
		case "ssm":
			return getEncryptParam(EnvVar)
		}
	}
	return EnvVar // not an ARN -> use the literal value
}

func getEnvStr(key string, fallback string) string {
	if valueStr, ok := os.LookupEnv(key); ok {
		log.WithField(key, valueStr).Info("EnvVar")
		return valueStr
	}
	return fallback
}

func getEnvStrs(key string, fallback []string) []string {
	if valueStr, ok := os.LookupEnv(key); ok {
		log.WithField(key, valueStr).Info("EnvVar")
		if valueStr == "" {
			return nil
		}
		return strings.Split(valueStr, ",")
	}
	return fallback
}

func getEnvBool(key string, fallback bool) bool {
	if valueStr, ok := os.LookupEnv(key); ok {
		log.WithField(key, valueStr).Info("EnvVar")
		valueBool := strings.ToLower(valueStr) == "true"
		return valueBool
	}
	return fallback
}

func getRegion() string {
	r, _ := regexp.Compile(`((?:af|il|ap|ca|eu|me|sa|us|cn|us\-gov|us\-iso|us\-isob)\-(?:central|north|(north(?:east|west))|south|south(?:east|west)|east|west)\-[1-9])`)
	log.WithField("SCIMEndpoint", cfg.SCIMEndpoint).Debug("getRegion()")
	Region := r.FindString(cfg.SCIMEndpoint)
	log.WithField("Region", Region).Info("getRegion()")
	return Region
}

// scimTenantRe reads the provisioning tenant id from a SCIM endpoint on either
// supported host: scim.<region>.amazonaws.com (IPv4 only) or
// scim.<region>.api.aws (dual-stack). Anchored, case-insensitive, port tolerant.
var scimTenantRe = regexp.MustCompile(`(?i)^https://scim\.[a-z0-9-]+\.(?:amazonaws\.com|api\.aws)(?::\d+)?/([^/]+)/scim(?:/|$)`)

// parseIssuerId returns the tenant id (original case) from a SCIM endpoint, or
// an error when the endpoint is not one of the two supported shapes.
func parseIssuerId(endpoint string) (string, error) {
	if m := scimTenantRe.FindStringSubmatch(endpoint); len(m) > 1 {
		return m[1], nil
	}
	return "", fmt.Errorf("cannot read the provisioning tenant id from the SCIM endpoint; expected https://scim.<region>.amazonaws.com/<tenant-id>/scim/v2 or https://scim.<region>.api.aws/<tenant-id>/scim/v2")
}

// getIssuerId stops the run when the tenant id cannot be read: with an empty id
// the expected IssuerArn matches nothing, every record is treated as foreign
// and adopted, and the delete-and-recreate protection never runs (#447).
func getIssuerId() string {
	log.WithField("SCIMEndpoint", cfg.SCIMEndpoint).Debug("getIssuerId()")
	IssuerId, err := parseIssuerId(cfg.SCIMEndpoint)
	if err != nil {
		log.WithError(err).Fatal("getIssuerId()")
	}
	log.WithField("IssuerId", IssuerId).Info("getIssuerId()")
	return IssuerId
}
func getAccountId() string {
	ctx := context.Background()

	log.WithField("cfg.Region", cfg.Region).Info("getAccountId()")
	awsCfg, err := aws_config.LoadDefaultConfig(ctx, aws_config.WithRegion(cfg.Region))
	if err != nil {
		log.Fatal(errors.Wrap(err, "getAccountId(): failed to load AWS config").Error())
	}

	client := sts.NewFromConfig(awsCfg)
	output, err := client.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		log.Fatal(errors.Wrap(err, "getAccountId(): failed to get caller identity").Error())
	}

	AccountId := aws.ToString(output.Account)
	log.WithField("AccountId", AccountId).Info("getAccountId()")
	return AccountId
}

func getIdentityStoreId() string {
	ctx := context.Background()

	log.WithField("cfg.Region", cfg.Region).Info("getIdentityStoreId()")
	cfg, err := aws_config.LoadDefaultConfig(ctx, aws_config.WithRegion(cfg.Region))
	if err != nil {
		log.Fatal(errors.Wrap(err, "getIdentityStoreId(): failed to load AWS config").Error())
	}

	client := ssoadmin.NewFromConfig(cfg)
	output, err := client.ListInstances(ctx, &ssoadmin.ListInstancesInput{})
	if err != nil {
		log.Fatal(errors.Wrap(err, "getIdentityStoreId(): Failed to list SSO instances").Error())
	}

	if len(output.Instances) == 0 {
		log.Fatal(errors.Wrap(err, "getIdentityStoreId(): no SSO instances found in region").Error())
	}

	IdentityStoreId := aws.ToString(output.Instances[0].IdentityStoreId)
	// The instance owner is the account that owns the Identity Center instance
	// (the management account for an organization instance). It is the account
	// in the ExternalId Issuer ARN, and differs from the caller account whenever
	// ssosync runs in a linked or delegated administrator account (issue #383).
	instanceOwnerAccountId = aws.ToString(output.Instances[0].OwnerAccountId)
	log.WithFields(log.Fields{
		"IdentityStoreId": IdentityStoreId,
		"InstanceArn":     aws.ToString(output.Instances[0].InstanceArn),
		"OwnerAccountId":  instanceOwnerAccountId,
	}).Info("getIdentityStoreId()")
	return IdentityStoreId
}

// instanceOwnerAccountId is the OwnerAccountId of the Identity Center instance,
// recorded by getIdentityStoreId() and used as the IssuerArn account.
var instanceOwnerAccountId string

// Where the IssuerArn account id came from (logged as AccountSource).
const (
	accountSourceInstanceOwner  = "instanceOwner"  // sso:ListInstances OwnerAccountId
	accountSourceCallerIdentity = "callerIdentity" // sts:GetCallerIdentity (fallback)
)

// issuerAccountId returns the account id for the IssuerArn. IAM Identity Center
// puts the account that owns the instance in the ExternalId Issuer, not the
// account ssosync runs in, so the instance owner is used whenever it is known.
// The caller account is only a fallback for when ListInstances returned no
// OwnerAccountId; it is fetched lazily so it is not looked up otherwise.
func issuerAccountId(ownerAccountId string, callerAccountId func() string) (accountId, source string) {
	if ownerAccountId != "" {
		return ownerAccountId, accountSourceInstanceOwner
	}
	return callerAccountId(), accountSourceCallerIdentity
}

// buildIssuerArn assembles the ExternalId Issuer ARN that IAM Identity Center
// stamps on users and groups provisioned through a SCIM provisioning tenant.
// The case of every component is preserved (the tenant id as it appears in the
// SCIM endpoint URL), so logs show the real value. Issuers are nevertheless
// COMPARED case-insensitively (internal/sync.go issuerMatches), because IAM
// Identity Center stamps the same tenant id with its original case on some
// records and lowercased on others, even among users of one tenant (issue
// #383); no exact spelling matches every record.
func buildIssuerArn(accountId, identityStoreId, issuerId string) string {
	return fmt.Sprintf(
		"arn:aws:identitystore::%s:identitystore/%s/provisioningtenant/%s",
		accountId,
		identityStoreId,
		issuerId,
	)
}

// getIssuerArn returns the ExternalId Issuer that IAM Identity Center stamps on
// users and groups provisioned through this SCIM tenant. identityStoreId must
// come from getIdentityStoreId(), which also records the instance owner account.
func getIssuerArn(identityStoreId string) string {
	accountId, source := issuerAccountId(instanceOwnerAccountId, getAccountId)
	issuerId := getIssuerId()
	IssuerArn := buildIssuerArn(accountId, identityStoreId, issuerId)
	log.WithFields(log.Fields{
		"IssuerArn":       IssuerArn,
		"AccountId":       accountId,
		"AccountSource":   source,
		"IdentityStoreId": identityStoreId,
		"IssuerId":        issuerId,
	}).Info("getIssuerArn()")
	if source == accountSourceCallerIdentity {
		log.WithField("AccountId", accountId).Warn("getIssuerArn(): sso:ListInstances returned no OwnerAccountId, so the caller account is used; if ssosync is not running in the account that owns the IAM Identity Center instance, the expected IssuerArn will not match and users/groups will be treated as foreign (issue #383)")
	}
	return IssuerArn
}

// googleCredentialsExplicit reports whether the CLI was given a key file
// explicitly, by flag or environment, rather than the "credentials.json" default.
func googleCredentialsExplicit() bool {
	if f := rootCmd.Flags().Lookup("google-credentials"); f != nil && f.Changed {
		return true
	}
	_, set := os.LookupEnv("SSOSYNC_GOOGLE_CREDENTIALS")
	return set
}

// lambdaAWSConfig loads the AWS SDK configuration for the function's own
// resources: the Secrets Manager secrets and SSM parameters its environment
// variables reference, and CodePipeline. They live in the function's region
// (AWS_REGION, set by Lambda), which is NOT necessarily the IAM Identity Center
// region in cfg.Region (taken from the SCIM endpoint by getRegion).
//
// cfg is package-level and survives between invocations of a warm container:
// on a cold start cfg.Region is still empty, but after the first run it holds
// the Identity Center region. Building these clients with cfg.Region therefore
// worked once and then looked for the secrets in the wrong region on every
// warm invocation whenever the two regions differ.
func lambdaAWSConfig(ctx context.Context) (aws.Config, error) {
	return aws_config.LoadDefaultConfig(ctx)
}

func configLambda() {
	ctx := context.Background()

	// Load AWS SDK configuration once
	var err error
	awsConfig, err = lambdaAWSConfig(ctx)
	if err != nil {
		log.Fatal(errors.Wrap(err, "Failed to load AWS SDK configuration").Error())
	}

	// Create clients once
	codePipelineClient = codepipeline.NewFromConfig(awsConfig)
	secretCache, err = secretcache.New(func(c *secretcache.Cache) {
		c.Client = secretsmanager.NewFromConfig(awsConfig)
	})
	if err != nil {
		log.Fatal(errors.Wrap(err, "Failed to create secret cache").Error())
	}

	// Get retreive sensitive values from envVars/Secrets Manager with caching
	cfg.CustomerID = getEnvSensitive("CUSTOMER_ID", config.DefaultCustomerID)
	cfg.GoogleAdmin = getEnvSensitive("GOOGLE_ADMIN", config.DefaultGoogleAdmin)
	// Keyless Google authentication (issue #345): GOOGLE_IMPERSONATE_SERVICE_ACCOUNT
	// selects it; GOOGLE_WIF_CONFIG is the optional Workload Identity Federation
	// credential configuration (inline JSON or a Secrets Manager / SSM Arn).
	// In keyless mode GOOGLE_CREDENTIALS has no default, so an unset value is
	// not mistaken for a key; setting both is rejected by google.Auth.Validate.
	cfg.GoogleImpersonateServiceAccount = getEnvSensitive("GOOGLE_IMPERSONATE_SERVICE_ACCOUNT", "")
	cfg.GoogleWIFConfig = getEnvSensitive("GOOGLE_WIF_CONFIG", "")
	googleCredentialsDefault := config.DefaultGoogleCredentials
	if cfg.GoogleImpersonateServiceAccount != "" {
		googleCredentialsDefault = ""
	}
	cfg.GoogleCredentials = getEnvSensitive("GOOGLE_CREDENTIALS", googleCredentialsDefault)
	// ATTRIBUTE_MAP accepts a Secrets Manager ARN, an SSM Parameter Store ARN
	// (both resolved to their stored JSON string by getEnvSensitive) or inline
	// JSON. The resolved string is parsed by the same shared loader used by the
	// CLI file flag. Empty -> DefaultAttributeMap, matching credentials
	// unset-value behaviour. (groups sync method only)
	attrMapRaw := getEnvSensitive("ATTRIBUTE_MAP", config.DefaultAttributeMapFile)
	attrMap, err := config.LoadAttributeMapsFromString(attrMapRaw)
	if err != nil {
		log.Fatal(errors.Wrap(err, "cannot load attribute map from ATTRIBUTE_MAP").Error())
	}
	cfg.AttributeMap = attrMap
	cfg.SCIMEndpoint = getEnvSensitive("SCIM_ENDPOINT", config.DefaultSCIMEndpoint)
	cfg.SCIMAccessToken = getEnvSensitive("SCIM_ACCESS_TOKEN", config.DefaultSCIMAccessToken)

	// Handle environment variables for other settings
	cfg.LogLevel = getEnvStr("LOG_LEVEL", config.DefaultLogLevel)
	cfg.LogFormat = getEnvStr("LOG_FORMAT", config.DefaultLogFormat)
	cfg.SyncMethod = getEnvStr("SYNC_METHOD", config.DefaultSyncMethod)
	cfg.UserMatch = getEnvStr("USER_MATCH", config.DefaultUserMatch)
	cfg.GroupMatch = getEnvStr("GROUP_MATCH", config.DefaultGroupMatch)
	cfg.IgnoreGroups = getEnvStrs("IGNORE_GROUPS", config.DefaultIgnoreGroups)
	cfg.IgnoreUsers = getEnvStrs("IGNORE_USERS", config.DefaultIgnoreUsers)
	cfg.IncludeGroups = getEnvStrs("INCLUDE_GROUPS", config.DefaultIncludeGroups)
	cfg.PrecacheOrgUnits = getEnvStrs("PRECACHE_ORG_UNITS", config.DefaultPrecacheOrgUnits)
	cfg.CacheMetrics = getEnvBool("CACHE_METRICS", config.DefaultCacheMetrics)
	cfg.DryRun = getEnvBool("DRY_RUN", config.DefaultDryRun)
	cfg.SyncSuspended = getEnvBool("SYNC_SUSPENDED", config.DefaultSyncSuspended)
	cfg.ForceExternalIdUpdate = getEnvBool("FORCE_EXTERNAL_ID_UPDATE", config.DefaultForceExternalIdUpdate)
	cfg.RetainUnmatched = getEnvBool("RETAIN_UNMATCHED", config.DefaultRetainUnmatched)
}

func getSecretFromCache(secretName string) string {
	value, err := secretCache.GetSecretString(secretName)
	if err != nil {
		log.Fatal(errors.Wrap(err, fmt.Sprintf("cannot read secret: %s", secretName)).Error())
	}
	return value
}

func getEncryptParam(parameterArn string) string {
	ctx := context.Background()

	ssmClient := ssm.NewFromConfig(awsConfig)
	output, err := ssmClient.GetParameter(ctx, &ssm.GetParameterInput{
		Name:           aws.String(parameterArn),
		WithDecryption: aws.Bool(true),
	})
	if err != nil {
		log.Fatal(errors.Wrap(err, fmt.Sprintf("failed to get SSM parameter: %s", parameterArn)).Error())
	}

	return aws.ToString(output.Parameter.Value)
}

func addFlags(_ *cobra.Command, cfg *config.Config) {
	rootCmd.PersistentFlags().BoolVarP(&cfg.Debug, "debug", "d", config.DefaultDebug, "enable verbose / debug logging")
	rootCmd.PersistentFlags().StringVarP(&cfg.LogFormat, "log-format", "", config.DefaultLogFormat, "log format")
	rootCmd.PersistentFlags().StringVarP(&cfg.LogLevel, "log-level", "", config.DefaultLogLevel, "log level")
	rootCmd.PersistentFlags().BoolVarP(&cfg.DryRun, "dry-run", "n", config.DefaultDryRun, "Do *not* perform any actions, instead list what would happen")
	rootCmd.PersistentFlags().BoolVarP(&cfg.SyncSuspended, "suspended", "", config.DefaultSyncSuspended, "included suspended users and their group memberships when syncing")
	rootCmd.Flags().StringVarP(&cfg.SCIMAccessToken, "access-token", "t", config.DefaultSCIMAccessToken, "AWS SSO SCIM API Access Token")
	rootCmd.Flags().StringVarP(&cfg.SCIMEndpoint, "endpoint", "e", config.DefaultSCIMEndpoint, "AWS SSO SCIM API Endpoint")
	rootCmd.Flags().StringVarP(&cfg.GoogleCredentials, "google-credentials", "c", config.DefaultGoogleCredentials, "path to Google Workspace credentials file (service-account key)")
	rootCmd.Flags().StringVar(&cfg.GoogleImpersonateServiceAccount, "google-impersonate-service-account", "", "keyless authentication (Workload Identity Federation): email of the Google service account to impersonate; replaces --google-credentials and requires --customer-id (not my_customer)")
	rootCmd.Flags().StringVar(&cfg.GoogleWIFConfig, "google-wif-config", "", "keyless authentication: path to a Workload Identity Federation credential configuration (external_account JSON) for the base credentials; default: Application Default Credentials")
	rootCmd.Flags().StringVar(&cfg.AttributeMapFile, "attribute-map-file", config.DefaultAttributeMapFile, "path to a JSON file containing the attribute map (groups sync method only); when unset the built-in default mapping is used")
	rootCmd.Flags().StringVarP(&cfg.GoogleAdmin, "google-admin", "u", config.DefaultGoogleAdmin, "legacy (key) authentication: Google Workspace admin to act on behalf of (domain-wide delegation); leave empty to have the service account call the Admin SDK as itself, with its own admin role (requires --customer-id). Not allowed with --google-impersonate-service-account")
	rootCmd.Flags().StringVar(&cfg.CustomerID, "customer-id", config.DefaultCustomerID, "Google Workspace customer ID to operate against (defaults to 'my_customer')")
	rootCmd.Flags().StringSliceVar(&cfg.IgnoreUsers, "ignore-users", config.DefaultIgnoreUsers, "ignores these Google Workspace users")
	rootCmd.Flags().StringSliceVar(&cfg.IgnoreGroups, "ignore-groups", config.DefaultIgnoreGroups, "ignores these Google Workspace groups")
	rootCmd.Flags().StringSliceVar(&cfg.IncludeGroups, "include-groups", config.DefaultIncludeGroups, "include only these Google Workspace groups, NOTE: only works when --sync-method 'users_groups'")
	rootCmd.Flags().StringVarP(&cfg.UserMatch, "user-match", "m", config.DefaultUserMatch, "Google Workspace Users filter query parameter, example: 'name:John*' 'name=John Doe,email:admin*', to sync all users in the directory specify '*'. For query syntax and more examples see: https://developers.google.com/admin-sdk/directory/v1/guides/search-users")
	rootCmd.Flags().StringVarP(&cfg.GroupMatch, "group-match", "g", config.DefaultGroupMatch, "Google Workspace Groups filter query parameter, example: 'name:Admin*' 'name=AWS-Admins,email:aws*', to sync all groups (and their member users) specify '*'. For query syntax and more examples see: https://developers.google.com/admin-sdk/directory/v1/guides/search-groups")
	rootCmd.Flags().StringVarP(&cfg.SyncMethod, "sync-method", "s", config.DefaultSyncMethod, "Sync method to use (users_groups|groups)")
	rootCmd.Flags().StringSliceVar(&cfg.PrecacheOrgUnits, "precache-ous", config.DefaultPrecacheOrgUnits, "A comma separated list of Google Workspace OrgUnitPaths to precache users from, each including its sub-OUs, e.g. '/' to precache all users within the organization or '/OU_1/OU 2,/OU3'. A path that cannot be queried, or has no users, is skipped with a warning. Precaching is disabled by default.")
	rootCmd.PersistentFlags().BoolVarP(&cfg.CacheMetrics, "cache-metrics", "", config.DefaultCacheMetrics, "Gather metrics for cache hits/miss, and output at end of run to help refine OrgUnitPath string.")
	rootCmd.PersistentFlags().BoolVarP(&cfg.ForceExternalIdUpdate, "force-externalid-update", "", config.DefaultForceExternalIdUpdate, "By default a when the ExternalId of Identity store user mismatches with the Google Workspace directory user with the same email address, the user id removed and a new user created to prevent inheritance of privileges from the old user. When set this flag forces the existing user to be updated, and means there is a risk of silent permission inheritance. If an email address is re-assigned in the Google Workspace Directory")
	rootCmd.PersistentFlags().BoolVarP(&cfg.RetainUnmatched, "retain-unmatched", "r", config.DefaultRetainUnmatched, "Retain 'local' users and groups that exist in the IAM Identity Store but cannot be matched to the Google Workspace directory, instead of deleting them. A 'local' user or group is one which has been created in the Identity Store directly and not synced via SCIM, from any external identity provider.")
}

// logVersion logs the build information goreleaser stamps into this package
// (see .goreleaser.yml ldflags), so every run's log, and so every bug report,
// shows which ssosync produced it.
func logVersion() {
	log.WithFields(log.Fields{
		"version": version,
		"commit":  commit,
		"date":    date,
		"builtBy": builtBy,
	}).Info("ssosync version")
}

func logConfig(cfg *config.Config) {
	// reset log format
	if cfg.LogFormat == "json" {
		log.SetFormatter(&log.JSONFormatter{})
	}

	if cfg.Debug {
		cfg.LogLevel = "debug"
	}

	// set the configured log level
	if level, err := log.ParseLevel(cfg.LogLevel); err == nil {
		log.SetLevel(level)
	}
}
