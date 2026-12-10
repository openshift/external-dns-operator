//go:build e2e
// +build e2e

package e2e_sts

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	r53types "github.com/aws/aws-sdk-go-v2/service/route53/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	configv1 "github.com/openshift/api/config/v1"
	routev1 "github.com/openshift/api/route/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"

	operatorv1beta1 "github.com/openshift/external-dns-operator/api/v1beta1"
	"github.com/openshift/external-dns-operator/pkg/utils"
	"github.com/openshift/external-dns-operator/test/common"
)

// This package contains the e2e coverage for OCP-74949: ExternalDNS operand
// authentication on an AWS STS (web identity / workload identity) cluster.
//
// Unlike the plain AWS e2e test, the provider credentials are not static access
// keys. Instead a dedicated IAM role is created which trusts the cluster's OIDC
// provider and is only assumable by the operand's service account via a
// projected bound service account token. The operand gets a credentials secret
// whose shared-credentials-file contains a `role_arn` plus a
// `web_identity_token_file` that points to the projected token path, which is
// exactly the STS credential contract the operator supports.
//
// Both the cluster's OIDC provider and the installer IAM credentials needed to
// create/delete the role are prerequisites. The test therefore skips itself on
// non-AWS, non-STS, shared-VPC and GovCloud clusters.

const (
	testNamespace   = "external-dns-test"
	testServiceName = "test-service"
	testRouteName   = "test-route"
	testCRName      = "test-extdns-sts"
	stsSecretName   = "aws-sts-creds"

	credentialsKey = "credentials"

	// Path/audience used by the operator for the projected bound service
	// account token (see pkg/operator/controller/externaldns/pod.go).
	boundSATokenMountPath = "/var/run/secrets/openshift/serviceaccount"
	awsCredentialsMount   = "/etc/kubernetes"
	awsCredentialsEnvVar  = "AWS_SHARED_CREDENTIALS_FILE"
	awsCredentialsEnvVal  = "/etc/kubernetes/aws-credentials"

	operandDeploymentTimeout = 5 * time.Minute

	// Bounds how long cleanup waits for the operand to remove the CNAME after the
	// source route is deleted.
	cleanupRecordDeletionTimeout = 3 * time.Minute

	// exDNSPermissionsPolicy grants the operand role the Route53 permissions
	// required by ExternalDNS. It mirrors
	// openshift/openshift-tests-private test/extended/testdata/router/extdns/sts-exdns-perms-policy.json.
	exDNSPermissionsPolicy = `{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": [
        "route53:ChangeResourceRecordSets"
      ],
      "Resource": [
        "arn:aws:route53:::hostedzone/*"
      ]
    },
    {
      "Effect": "Allow",
      "Action": [
        "route53:ListHostedZones",
        "route53:ListResourceRecordSets",
        "route53:ListTagsForResource"
      ],
      "Resource": [
        "*"
      ]
    }
  ]
}`
)

var (
	r53Client *route53.Client
	iamClient *iam.Client
	stsClient *sts.Client

	baseDomain       string
	hostedZoneID     string
	infraName        string
	oidcIssuer       string
	operandNamespace string
)

func TestMain(m *testing.M) {
	openshiftCI := common.IsOpenShift()
	platformType, err := common.GetPlatformType(openshiftCI)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to determine platform type: %v\n", err)
		os.Exit(1)
	}
	if !strings.EqualFold(platformType, string(configv1.AWSPlatformType)) {
		fmt.Fprintf(os.Stderr, "Skipping STS e2e test: platform %q is not AWS\n", platformType)
		os.Exit(0)
	}
	if common.SkipProvider(platformType) {
		fmt.Fprintf(os.Stderr, "Skipping STS e2e test for the provider %q!\n", platformType)
		os.Exit(0)
	}

	ctx := context.TODO()

	// The test is only meaningful on a cluster that uses STS/workload identity.
	// An empty serviceAccountIssuer means the cluster is not configured for it.
	auth := &configv1.Authentication{}
	if err := common.KubeClient.Get(ctx, types.NamespacedName{Name: "cluster"}, auth); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to get authentication 'cluster': %v\n", err)
		os.Exit(1)
	}
	oidcIssuer = strings.TrimPrefix(strings.TrimSpace(auth.Spec.ServiceAccountIssuer), "https://")
	if oidcIssuer == "" {
		fmt.Fprintln(os.Stderr, "Skipping STS e2e test: cluster does not use STS/web identity (serviceAccountIssuer is empty)")
		os.Exit(0)
	}

	dnsConfig := &configv1.DNS{}
	if err := common.KubeClient.Get(ctx, types.NamespacedName{Name: "cluster"}, dnsConfig); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to get dns 'cluster': %v\n", err)
		os.Exit(1)
	}

	// On shared VPC clusters the private zone IAM role is pre-provisioned and the
	// assume-role flow is covered by the dedicated shared VPC e2e test.
	if dnsConfig.Spec.Platform.AWS != nil && dnsConfig.Spec.Platform.AWS.PrivateZoneIAMRole != "" {
		fmt.Fprintln(os.Stderr, "Skipping STS e2e test: shared VPC clusters are covered by the shared VPC e2e test")
		os.Exit(0)
	}

	baseDomain = dnsConfig.Spec.BaseDomain
	if baseDomain == "" {
		fmt.Fprintln(os.Stderr, "Skipping STS e2e test: dns 'cluster' has no baseDomain")
		os.Exit(0)
	}
	if dnsConfig.Spec.PrivateZone != nil {
		hostedZoneID = strings.TrimPrefix(dnsConfig.Spec.PrivateZone.ID, "/hostedzone/")
	}

	infra := &configv1.Infrastructure{}
	if err := common.KubeClient.Get(ctx, types.NamespacedName{Name: "cluster"}, infra); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to get infrastructure 'cluster': %v\n", err)
		os.Exit(1)
	}
	infraName = infra.Status.InfrastructureName
	region := ""
	if infra.Status.PlatformStatus != nil && infra.Status.PlatformStatus.AWS != nil {
		region = infra.Status.PlatformStatus.AWS.Region
	}
	if strings.Contains(region, "us-gov") {
		fmt.Fprintln(os.Stderr, "Skipping STS e2e test: GovCloud regions are not supported")
		os.Exit(0)
	}

	operandNamespace = common.OperatorNamespace
	if os.Getenv("E2E_SEPARATE_OPERAND_NAMESPACE") == "true" {
		operandNamespace = "external-dns"
	}

	cfg, err := loadAWSConfig(ctx, region, openshiftCI)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load AWS configuration: %v\n", err)
		os.Exit(1)
	}
	r53Client = route53.NewFromConfig(cfg)
	iamClient = iam.NewFromConfig(cfg)
	stsClient = sts.NewFromConfig(cfg)

	if hostedZoneID == "" {
		hostedZoneID, err = lookupHostedZoneIDByName(ctx, baseDomain)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to look up hosted zone for %q: %v\n", baseDomain, err)
			fmt.Fprintln(os.Stderr, "Ensure the AWS credentials are valid (temporary credentials also need AWS_SESSION_TOKEN) and allow route53:ListHostedZonesByName.")
			os.Exit(1)
		}
		if hostedZoneID == "" {
			fmt.Fprintf(os.Stderr, "Skipping STS e2e test: no private hosted zone named %q exists in the cluster account\n", baseDomain)
			os.Exit(0)
		}
	}

	if err := common.EnsureOperandResources(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to ensure operand resources: %v\n", err)
		os.Exit(1)
	}

	os.Exit(m.Run())
}

// TestExternalDNSOnSTSCluster validates that the ExternalDNS operand authenticates to AWS with an
// STS web-identity role (OCP-74949) and that records are created and removed accordingly.
func TestExternalDNSOnSTSCluster(t *testing.T) {
	ctx := context.TODO()

	t.Logf("Ensuring test namespace %q", testNamespace)
	if err := ensureNamespace(ctx, testNamespace); err != nil {
		t.Fatalf("Failed to ensure namespace %s: %v", testNamespace, err)
	}

	subject := buildServiceAccountSubject(testCRName)
	roleName := fmt.Sprintf("%s-%s", infraName, "stse2e-"+randomLabel(6))
	t.Logf("Creating IAM role %q trusting OIDC provider %q for subject %q", roleName, oidcIssuer, subject)
	roleARN, err := createExDNSRole(ctx, iamClient, roleName, oidcIssuer, subject)
	if err != nil {
		t.Fatalf("Failed to create IAM role: %v", err)
	}
	t.Cleanup(func() {
		t.Logf("Deleting IAM role %q", roleName)
		if err := deleteExDNSRole(context.TODO(), iamClient, roleName); err != nil {
			t.Errorf("Failed to delete IAM role %q: %v", roleName, err)
		}
	})

	t.Logf("Creating STS credentials secret %s/%s", common.OperatorNamespace, stsSecretName)
	secret := buildSTSSecret(stsSecretName, common.OperatorNamespace, roleARN)
	if err := createOrReplaceSecret(ctx, secret); err != nil {
		t.Fatalf("Failed to create STS credentials secret %s/%s: %v", secret.Namespace, secret.Name, err)
	}
	t.Cleanup(func() {
		if err := common.KubeClient.Delete(context.TODO(), secret); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("Failed to delete secret %s/%s: %v", secret.Namespace, secret.Name, err)
		}
	})

	t.Logf("Creating ExternalDNS %q using STS credentials", testCRName)
	extDNS := buildExternalDNS(testCRName, hostedZoneID, stsSecretName)
	if err := common.KubeClient.Create(ctx, extDNS); err != nil {
		t.Fatalf("Failed to create external DNS %q: %v", testCRName, err)
	}
	t.Cleanup(func() {
		if err := common.KubeClient.Delete(context.TODO(), extDNS); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("Failed to delete external DNS %q: %v", testCRName, err)
		}
	})

	t.Log("Waiting for the operand deployment and verifying the STS wiring")
	verifyOperandSTSWiring(t, ctx, operandNamespace, testCRName)

	// Create a route whose host falls into the cluster's private zone. The
	// ExternalDNS operand must publish a CNAME for it using the STS role.
	host := fmt.Sprintf("%s.%s", randomLabel(10), baseDomain)
	t.Logf("Creating source route %s/%s for host %q", testNamespace, testRouteName, host)
	route := buildRoute(testRouteName, testNamespace, host, testServiceName)
	if err := common.KubeClient.Create(ctx, route); err != nil {
		t.Fatalf("Failed to create route %s/%s: %v", testNamespace, testRouteName, err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.TODO()
		if err := common.KubeClient.Delete(cleanupCtx, route); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("Failed to delete route %s/%s: %v", testNamespace, testRouteName, err)
			return
		}
		// Give the operand a bounded chance to remove the CNAME (and the
		// ownership TXT record written with it) before the cleanup below deletes
		// the ExternalDNS CR and then the IAM role it needs to do so. A timeout
		// is logged instead of failing, so the remaining cleanup still runs.
		t.Logf("Waiting for the CNAME record for %q to be removed during cleanup", host)
		waitForRecordGone(t, cleanupCtx, hostedZoneID, host)
	})

	routerCName := waitForRouteCanonicalHostname(t, ctx, types.NamespacedName{Namespace: testNamespace, Name: testRouteName})
	t.Logf("Route admitted with router canonical name %q", routerCName)

	t.Logf("Verifying that ExternalDNS created the CNAME record for %q", host)
	verifyRecordCreated(t, ctx, hostedZoneID, host, routerCName)

	// Deleting the source route must make ExternalDNS remove the record using the STS role.
	t.Logf("Deleting source route and verifying that the DNS record is removed")
	if err := common.KubeClient.Delete(ctx, route); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("Failed to delete route %s/%s: %v", testNamespace, testRouteName, err)
	}
	verifyRecordDeleted(t, ctx, hostedZoneID, host)
}

// loadAWSConfig builds an AWS SDK config using the credentials available to the e2e harness.
//
// An explicit shared credentials file wins: Prow/ci-operator STS jobs mount the
// cluster profile and expose it via AWS_SHARED_CREDENTIALS_FILE or
// CLUSTER_PROFILE_DIR/.awscred. Clusters installed with credentialsMode: Manual
// (STS) do not have the kube-system/aws-creds secret, so the cluster profile is
// the only source of the account credentials needed to bootstrap the operand role.
func loadAWSConfig(ctx context.Context, region string, openshiftCI bool) (aws.Config, error) {
	if region == "" {
		region = "us-east-1"
	}

	credsFile := os.Getenv("AWS_SHARED_CREDENTIALS_FILE")
	if credsFile == "" {
		if dir := os.Getenv("CLUSTER_PROFILE_DIR"); dir != "" {
			candidate := filepath.Join(dir, ".awscred")
			_, statErr := os.Stat(candidate)
			switch {
			case statErr == nil:
				credsFile = candidate
			case !os.IsNotExist(statErr):
				return aws.Config{}, fmt.Errorf("failed to stat AWS credentials file %q: %w", candidate, statErr)
			}
		}
	}
	if credsFile != "" {
		// Select the profile programmatically. The SDK then resolves credentials
		// from the selected profile/profile file and skips the environment, so
		// AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY cannot take precedence over the
		// file the job asked us to use. This also covers non-static profiles such
		// as credential_process and SSO. Shared config files keep their defaults so
		// a profile that only exists in ~/.aws/config still resolves.
		profile := os.Getenv("AWS_PROFILE")
		if profile == "" {
			profile = os.Getenv("AWS_DEFAULT_PROFILE")
		}
		if profile == "" {
			profile = config.DefaultSharedConfigProfile
		}
		cfg, err := config.LoadDefaultConfig(ctx,
			config.WithRegion(region),
			config.WithSharedConfigProfile(profile),
			config.WithSharedCredentialsFiles([]string{credsFile}),
		)
		if err != nil {
			return aws.Config{}, fmt.Errorf("failed to load AWS credentials for profile %q from %q: %w", profile, credsFile, err)
		}
		return cfg, nil
	}

	if !openshiftCI {
		// Local runs: use the SDK's default credential chain so temporary
		// credentials (AWS_ACCESS_KEY_ID + AWS_SECRET_ACCESS_KEY + AWS_SESSION_TOKEN),
		// shared profiles, SSO, and instance roles all work.
		return config.LoadDefaultConfig(ctx, config.WithRegion(region))
	}

	// Mint-credentials clusters keep the installer credentials in kube-system.
	data, err := common.RootCredentials("aws-creds")
	if err != nil {
		return aws.Config{}, fmt.Errorf("failed to get AWS credentials: %w", err)
	}
	keyID := string(data["aws_access_key_id"])
	secretKey := string(data["aws_secret_access_key"])
	sessionToken := string(data["aws_session_token"])
	if keyID == "" || secretKey == "" {
		return aws.Config{}, fmt.Errorf("aws-creds secret is missing aws_access_key_id/aws_secret_access_key")
	}

	return config.LoadDefaultConfig(ctx,
		config.WithRegion(region),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(keyID, secretKey, sessionToken)),
	)
}

func ensureNamespace(ctx context.Context, name string) error {
	err := common.KubeClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

func buildServiceAccountSubject(crName string) string {
	return fmt.Sprintf("system:serviceaccount:%s:external-dns-%s", operandNamespace, crName)
}

// createExDNSRole creates an IAM role trusting the cluster OIDC provider for the given
// service account subject, then attaches the inline ExternalDNS Route53 policy. It returns the role ARN.
func createExDNSRole(ctx context.Context, client *iam.Client, roleName, oidcName, subject string) (string, error) {
	account, err := getAWSAccount(ctx)
	if err != nil {
		return "", err
	}

	oidcARN := fmt.Sprintf("arn:aws:iam::%s:oidc-provider/%s", account, oidcName)
	trustPolicy := fmt.Sprintf(`{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": {
        "Federated": "%s"
      },
      "Action": "sts:AssumeRoleWithWebIdentity",
      "Condition": {
        "StringEquals": {
          "%s:sub": "%s"
        }
      }
    }
  ]
}`, oidcARN, oidcName, subject)

	out, err := client.CreateRole(ctx, &iam.CreateRoleInput{
		RoleName:                 aws.String(roleName),
		AssumeRolePolicyDocument: aws.String(trustPolicy),
		Description:              aws.String("ExternalDNS operator STS e2e test role"),
	})
	if err != nil {
		return "", fmt.Errorf("failed to create IAM role %q: %w", roleName, err)
	}

	_, err = client.PutRolePolicy(ctx, &iam.PutRolePolicyInput{
		RoleName:       aws.String(roleName),
		PolicyName:     aws.String(roleName + "-perms"),
		PolicyDocument: aws.String(exDNSPermissionsPolicy),
	})
	if err != nil {
		// Roll back the role so a partial failure does not leak a policy-less role.
		// Report a rollback failure too: the caller only registers cleanup after
		// this function succeeds, so a leaked role would otherwise go unnoticed.
		if rollbackErr := deleteExDNSRole(ctx, client, roleName); rollbackErr != nil {
			return "", fmt.Errorf("failed to attach inline policy to IAM role %q: %w (rollback delete also failed: %v)", roleName, err, rollbackErr)
		}
		return "", fmt.Errorf("failed to attach inline policy to IAM role %q: %w", roleName, err)
	}

	return aws.ToString(out.Role.Arn), nil
}

// apiError matches smithy.APIError without importing smithy-go (an indirect
// dependency of the AWS SDK).
type apiError interface {
	ErrorCode() string
}

func isIAMNotFound(err error) bool {
	var apiErr apiError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchEntity"
}

func isIAMRetryable(err error) bool {
	var apiErr apiError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.ErrorCode() {
	case "DeleteConflict", "Throttling", "ThrottlingException", "ServiceFailure", "RequestLimitExceeded":
		return true
	}
	return false
}

// deleteExDNSRole removes the inline policy and then the role. Both deletions are
// attempted (IAM returns DeleteConflict until the inline policy deletion has
// propagated), already-absent resources are treated as success, and any remaining
// error is returned so cleanup failures fail the test.
func deleteExDNSRole(ctx context.Context, client *iam.Client, roleName string) error {
	var errs []error

	if _, err := client.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{
		RoleName:   aws.String(roleName),
		PolicyName: aws.String(roleName + "-perms"),
	}); err != nil && !isIAMNotFound(err) {
		errs = append(errs, fmt.Errorf("failed to delete inline policy from IAM role %q: %w", roleName, err))
	}

	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		_, err := client.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String(roleName)})
		switch {
		case err == nil, isIAMNotFound(err):
			return true, nil
		case isIAMRetryable(err):
			return false, nil
		default:
			return false, err
		}
	})
	if err != nil {
		errs = append(errs, fmt.Errorf("failed to delete IAM role %q: %w", roleName, err))
	}

	return errors.Join(errs...)
}

func getAWSAccount(ctx context.Context) (string, error) {
	out, err := stsClient.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", fmt.Errorf("failed to get AWS caller identity: %w", err)
	}
	account := aws.ToString(out.Account)
	if account == "" {
		return "", fmt.Errorf("AWS caller identity returned an empty account")
	}
	return account, nil
}

// buildSTSSecret returns the web-identity credentials secret consumed by the operator.
func buildSTSSecret(name, namespace, roleARN string) *corev1.Secret {
	creds := fmt.Sprintf("[default]\nsts_regional_endpoints = regional\nrole_arn = %s\nweb_identity_token_file = %s/token\n",
		roleARN, boundSATokenMountPath)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		StringData: map[string]string{
			credentialsKey: creds,
		},
	}
}

func createOrReplaceSecret(ctx context.Context, secret *corev1.Secret) error {
	existing := &corev1.Secret{}
	err := common.KubeClient.Get(ctx, types.NamespacedName{Namespace: secret.Namespace, Name: secret.Name}, existing)
	if apierrors.IsNotFound(err) {
		return common.KubeClient.Create(ctx, secret)
	}
	if err != nil {
		return err
	}
	// Preserve the resource version so the update is accepted by the API server.
	secret.ResourceVersion = existing.ResourceVersion
	return common.KubeClient.Update(ctx, secret)
}

func buildExternalDNS(name, zoneID, secretName string) *operatorv1beta1.ExternalDNS {
	return &operatorv1beta1.ExternalDNS{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: operatorv1beta1.ExternalDNSSpec{
			Domains: []operatorv1beta1.ExternalDNSDomain{
				{
					ExternalDNSDomainUnion: operatorv1beta1.ExternalDNSDomainUnion{
						MatchType: operatorv1beta1.DomainMatchTypeExact,
						Name:      ptr.To(baseDomain),
					},
					FilterType: operatorv1beta1.FilterTypeInclude,
				},
			},
			Zones: []string{zoneID},
			Source: operatorv1beta1.ExternalDNSSource{
				ExternalDNSSourceUnion: operatorv1beta1.ExternalDNSSourceUnion{
					Type:        operatorv1beta1.SourceTypeRoute,
					LabelFilter: utils.MustParseLabelSelector("external-dns.mydomain.org/publish=yes"),
				},
				HostnameAnnotationPolicy: operatorv1beta1.HostnameAnnotationPolicyIgnore,
			},
			Provider: operatorv1beta1.ExternalDNSProvider{
				Type: operatorv1beta1.ProviderTypeAWS,
				AWS: &operatorv1beta1.ExternalDNSAWSProviderOptions{
					Credentials: operatorv1beta1.SecretReference{Name: secretName},
				},
			},
		},
	}
}

func buildRoute(name, namespace, host, svcName string) *routev1.Route {
	return &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
			Labels: map[string]string{
				"external-dns.mydomain.org/publish": "yes",
			},
		},
		Spec: routev1.RouteSpec{
			Host: host,
			To: routev1.RouteTargetReference{
				Name: svcName,
			},
		},
	}
}

// verifyOperandSTSWiring waits for the operand deployment to become available and then asserts
// that the operator wired the STS credential sources (credentials secret plus projected bound SA token).
func verifyOperandSTSWiring(t *testing.T, ctx context.Context, namespace, crName string) {
	t.Helper()

	key := types.NamespacedName{Namespace: namespace, Name: "external-dns-" + crName}
	var deployment *appsv1.Deployment
	if err := wait.PollUntilContextTimeout(ctx, 2*time.Second, operandDeploymentTimeout, true, func(ctx context.Context) (bool, error) {
		current := &appsv1.Deployment{}
		if err := common.KubeClient.Get(ctx, key, current); err != nil {
			t.Logf("Operand deployment %s not found yet: %v", key, err)
			return false, nil
		}
		for _, cond := range current.Status.Conditions {
			if cond.Type == appsv1.DeploymentAvailable && cond.Status == corev1.ConditionTrue {
				deployment = current
				return true, nil
			}
		}
		t.Logf("Operand deployment %s is not available yet", key)
		return false, nil
	}); err != nil {
		t.Fatalf("Operand deployment %s did not become available: %v", key, err)
	}

	volumes := map[string]corev1.Volume{}
	for _, v := range deployment.Spec.Template.Spec.Volumes {
		volumes[v.Name] = v
	}

	credsVol, ok := volumes["aws-credentials"]
	if !ok || credsVol.Secret == nil || credsVol.Secret.SecretName == "" {
		t.Errorf("Operand deployment %s is missing the aws-credentials secret volume", key)
	}

	tokenVol, ok := volumes["bound-sa-token"]
	if !ok || tokenVol.Projected == nil {
		t.Fatalf("Operand deployment %s is missing the bound-sa-token projected volume", key)
	}
	tokenAudience := ""
	for _, src := range tokenVol.Projected.Sources {
		if src.ServiceAccountToken != nil {
			tokenAudience = src.ServiceAccountToken.Audience
		}
	}
	if tokenAudience != "openshift" {
		t.Errorf("Operand deployment %s bound-sa-token audience is %q, expected %q", key, tokenAudience, "openshift")
	}

	var container *corev1.Container
	for i := range deployment.Spec.Template.Spec.Containers {
		if strings.HasPrefix(deployment.Spec.Template.Spec.Containers[i].Name, "external-dns") {
			container = &deployment.Spec.Template.Spec.Containers[i]
			break
		}
	}
	if container == nil {
		t.Fatalf("Operand deployment %s has no external-dns container", key)
	}

	envFound := false
	for _, env := range container.Env {
		if env.Name == awsCredentialsEnvVar {
			envFound = true
			if env.Value != awsCredentialsEnvVal {
				t.Errorf("Operand container env %s is %q, expected %q", awsCredentialsEnvVar, env.Value, awsCredentialsEnvVal)
			}
		}
	}
	if !envFound {
		t.Errorf("Operand container is missing env %s", awsCredentialsEnvVar)
	}

	credsMount, tokenMount := false, false
	for _, m := range container.VolumeMounts {
		switch m.Name {
		case "aws-credentials":
			credsMount = m.MountPath == awsCredentialsMount && m.ReadOnly
		case "bound-sa-token":
			tokenMount = m.MountPath == boundSATokenMountPath && m.ReadOnly
		}
	}
	if !credsMount {
		t.Errorf("Operand container is missing the read-only aws-credentials mount at %s", awsCredentialsMount)
	}
	if !tokenMount {
		t.Errorf("Operand container is missing the read-only bound-sa-token mount at %s", boundSATokenMountPath)
	}
}

func waitForRouteCanonicalHostname(t *testing.T, ctx context.Context, key types.NamespacedName) string {
	t.Helper()

	var canonicalName string
	if err := wait.PollUntilContextTimeout(ctx, common.DnsPollingInterval, common.DnsPollingTimeout, true, func(ctx context.Context) (bool, error) {
		current := &routev1.Route{}
		if err := common.KubeClient.Get(ctx, key, current); err != nil {
			t.Logf("Failed to get route %s: %v", key, err)
			return false, nil
		}
		if len(current.Status.Ingress) < 1 {
			t.Logf("Route %s has not been acknowledged by the router yet", key)
			return false, nil
		}
		canonicalName = current.Status.Ingress[0].RouterCanonicalHostname
		return canonicalName != "", nil
	}); err != nil {
		t.Fatalf("Failed to retrieve router canonical hostname for route %s: %v", key, err)
	}
	return canonicalName
}

func verifyRecordCreated(t *testing.T, ctx context.Context, zoneID, host, expectedTarget string) {
	t.Helper()

	if err := wait.PollUntilContextTimeout(ctx, common.DnsPollingInterval, common.DnsPollingTimeout, true, func(ctx context.Context) (bool, error) {
		values, err := getRecordValues(ctx, zoneID, host, string(r53types.RRTypeCname))
		if err != nil {
			t.Logf("Failed to list records for %q: %v", host, err)
			return false, nil
		}
		if len(values) == 0 {
			t.Logf("No CNAME record for %q yet", host)
			return false, nil
		}
		if !hasValue(values, expectedTarget) {
			t.Logf("CNAME record %q has values %v, expected target %q", host, values, expectedTarget)
			return false, nil
		}
		t.Logf("CNAME record %q found with expected target %q", host, expectedTarget)
		return true, nil
	}); err != nil {
		t.Fatalf("ExternalDNS did not create the expected CNAME record for %q using STS credentials: %v", host, err)
	}
}

func verifyRecordDeleted(t *testing.T, ctx context.Context, zoneID, host string) {
	t.Helper()

	if err := wait.PollUntilContextTimeout(ctx, common.DnsPollingInterval, common.DnsPollingTimeout, true, func(ctx context.Context) (bool, error) {
		values, err := getRecordValues(ctx, zoneID, host, string(r53types.RRTypeCname))
		if err != nil {
			t.Logf("Failed to list records for %q: %v", host, err)
			return false, nil
		}
		if len(values) != 0 {
			t.Logf("CNAME record %q still present, waiting for deletion", host)
			return false, nil
		}
		return true, nil
	}); err != nil {
		t.Fatalf("ExternalDNS did not delete the CNAME record for %q after the source was removed: %v", host, err)
	}
}

// waitForRecordGone waits a bounded amount of time for the CNAME record to be
// removed and only logs a timeout, so it is safe to call from cleanup.
func waitForRecordGone(t *testing.T, ctx context.Context, zoneID, host string) {
	t.Helper()

	if err := wait.PollUntilContextTimeout(ctx, common.DnsPollingInterval, cleanupRecordDeletionTimeout, true, func(ctx context.Context) (bool, error) {
		values, err := getRecordValues(ctx, zoneID, host, string(r53types.RRTypeCname))
		if err != nil {
			t.Logf("Failed to list records for %q during cleanup: %v", host, err)
			return false, nil
		}
		if len(values) != 0 {
			t.Logf("CNAME record %q still present, waiting for deletion", host)
			return false, nil
		}
		return true, nil
	}); err != nil {
		t.Logf("CNAME record %q was not removed before the cleanup timeout: %v", host, err)
	}
}

// getRecordValues returns the values of the record set matching name+type exactly, or an empty map if absent.
func getRecordValues(ctx context.Context, zoneID, name, recordType string) (map[string]struct{}, error) {
	out, err := r53Client.ListResourceRecordSets(ctx, &route53.ListResourceRecordSetsInput{
		HostedZoneId:    aws.String(zoneID),
		StartRecordName: aws.String(name),
		StartRecordType: r53types.RRType(recordType),
		MaxItems:        aws.Int32(1),
	})
	if err != nil {
		return nil, err
	}

	values := map[string]struct{}{}
	for _, rr := range out.ResourceRecordSets {
		if !strings.EqualFold(fqdn(aws.ToString(rr.Name)), fqdn(name)) {
			continue
		}
		if string(rr.Type) != recordType {
			continue
		}
		if rr.AliasTarget != nil {
			values[fqdn(aws.ToString(rr.AliasTarget.DNSName))] = struct{}{}
		}
		for _, record := range rr.ResourceRecords {
			values[fqdn(aws.ToString(record.Value))] = struct{}{}
		}
	}
	return values, nil
}

func fqdn(name string) string {
	return strings.ToLower(strings.TrimSuffix(name, ".") + ".")
}

func hasValue(set map[string]struct{}, want string) bool {
	_, found := set[fqdn(want)]
	return found
}

// lookupHostedZoneIDByName returns the ID of the private hosted zone whose name
// matches the given domain. It is a fallback for clusters whose dns.config does
// not expose spec.privateZone; public zones with the same name are ignored so the
// test keeps exercising the private zone.
func lookupHostedZoneIDByName(ctx context.Context, domain string) (string, error) {
	out, err := r53Client.ListHostedZonesByName(ctx, &route53.ListHostedZonesByNameInput{
		DNSName: aws.String(domain),
	})
	if err != nil {
		return "", fmt.Errorf("failed to list hosted zones by name %q: %w", domain, err)
	}
	for _, zone := range out.HostedZones {
		if zone.Config == nil || !zone.Config.PrivateZone {
			continue
		}
		if strings.EqualFold(fqdn(aws.ToString(zone.Name)), fqdn(domain)) {
			return strings.TrimPrefix(aws.ToString(zone.Id), "/hostedzone/"), nil
		}
	}
	return "", nil
}

func randomLabel(n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	for i := range b {
		b[i] = chars[rand.Intn(len(chars))]
	}
	return string(b)
}
