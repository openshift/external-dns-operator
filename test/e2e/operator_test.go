//go:build e2e
// +build e2e

package e2e

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openshift/external-dns-operator/test/common"

	configv1 "github.com/openshift/api/config/v1"
	routev1 "github.com/openshift/api/route/v1"

	operatorv1beta1 "github.com/openshift/external-dns-operator/api/v1beta1"
	"github.com/openshift/external-dns-operator/pkg/version"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

const (
	baseZoneDomain     = "example-test.info"
	testNamespace      = "external-dns-test"
	testServiceName    = "test-service"
	testRouteName      = "test-route"
	testExtDNSName     = "test-extdns"
	rbacTestExtDNSName = "rbac-test-extdns"
	rbacTestEditorUser = "rbac-e2e-editor"
	rbacTestViewerUser = "rbac-e2e-viewer"
)

var (
	nameServers      []string
	hostedZoneID     string
	helper           providerTestHelper
	hostedZoneDomain = baseZoneDomain
)

func initProviderHelper(openshiftCI bool, platformType string) (providerTestHelper, error) {
	switch platformType {
	case string(configv1.AWSPlatformType):
		return newAWSHelper(openshiftCI)
	case string(configv1.AzurePlatformType):
		return newAzureHelper()
	case string(configv1.GCPPlatformType):
		return newGCPHelper(openshiftCI)
	case infobloxDNSProvider:
		return newInfobloxHelper()
	default:
		return nil, fmt.Errorf("unsupported provider: %q", platformType)
	}
}

func TestMain(m *testing.M) {
	var (
		err          error
		platformType string
		openshiftCI  bool
	)

	openshiftCI = common.IsOpenShift()
	platformType, err = common.GetPlatformType(openshiftCI)
	if err != nil {
		fmt.Printf("Failed to determine platform type: %v\n", err)
		os.Exit(1)
	}

	if common.SkipProvider(platformType) {
		fmt.Printf("Skipping e2e test for the provider %q!\n", platformType)
		os.Exit(0)
	}

	if version.SHORTCOMMIT != "" {
		hostedZoneDomain = strconv.FormatInt(time.Now().Unix(), 10) + "." + version.SHORTCOMMIT + "." + baseZoneDomain
	}

	if helper, err = initProviderHelper(openshiftCI, platformType); err != nil {
		fmt.Printf("Failed to init provider helper: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Ensuring hosted zone: %s\n", hostedZoneDomain)
	hostedZoneID, nameServers, err = helper.ensureHostedZone(hostedZoneDomain)
	if err != nil {
		fmt.Printf("Failed to created hosted zone for domain %s: %v\n", hostedZoneDomain, err)
		os.Exit(1)
	}

	if err = common.EnsureOperandResources(context.TODO()); err != nil {
		fmt.Printf("Failed to ensure operand resources: %v\n", err)
		os.Exit(1)
	}

	exitStatus := m.Run()

	fmt.Printf("Deleting hosted zone: %s\n", hostedZoneDomain)
	err = helper.deleteHostedZone(hostedZoneID, hostedZoneDomain)
	if err != nil {
		fmt.Printf("Failed to delete hosted zone %s: %v\n", hostedZoneID, err)
		os.Exit(1)
	}
	os.Exit(exitStatus)
}

func TestOperatorAvailable(t *testing.T) {
	expected := []appsv1.DeploymentCondition{
		{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue},
	}
	if err := waitForOperatorDeploymentStatusCondition(context.TODO(), t, common.KubeClient, expected...); err != nil {
		t.Errorf("Did not get expected available condition: %v", err)
	}
}

func TestExternalDNSWithRoute(t *testing.T) {
	t.Log("Ensuring test namespace")
	err := common.KubeClient.Create(context.TODO(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}})
	if err != nil && !errors.IsAlreadyExists(err) {
		t.Fatalf("Failed to ensure namespace %s: %v", testNamespace, err)
	}

	// secret is needed only for DNS providers which cannot get their credentials from CCO
	// namely Infobox, BlueCat
	t.Log("Creating credentials secret")
	credSecret := helper.makeCredentialsSecret(common.OperatorNamespace)
	err = common.KubeClient.Create(context.TODO(), credSecret)
	if err != nil {
		t.Fatalf("Failed to create credentials secret %s/%s: %v", credSecret.Namespace, credSecret.Name, err)
	}

	t.Log("Creating external dns instance with source type route")
	extDNS := helper.buildOpenShiftExternalDNS(testExtDNSName, hostedZoneID, hostedZoneDomain, "", credSecret)
	if err := common.KubeClient.Create(context.TODO(), &extDNS); err != nil {
		t.Fatalf("Failed to create external DNS %q: %v", testExtDNSName, err)
	}
	defer func() {
		_ = common.KubeClient.Delete(context.TODO(), &extDNS)
	}()

	// create a route with the annotation targeted by the ExternalDNS resource
	t.Log("Creating source route")
	testRouteHost := "myroute." + hostedZoneDomain
	route := testRoute(testRouteName, testNamespace, testRouteHost, testServiceName)
	if err := common.KubeClient.Create(context.TODO(), route); err != nil {
		t.Fatalf("Failed to create test route %s/%s: %v", testNamespace, testRouteName, err)
	}
	defer func() {
		_ = common.KubeClient.Delete(context.TODO(), route)
	}()
	t.Logf("Created Route Host is %v", testRouteHost)

	// get the router canonical name
	var targetRoute routev1.Route
	if err := wait.PollUntilContextTimeout(context.TODO(), common.DnsPollingInterval, common.DnsPollingTimeout, true, func(ctx context.Context) (done bool, err error) {
		t.Log("Waiting for the route to be acknowledged by the router")
		err = common.KubeClient.Get(ctx, types.NamespacedName{
			Namespace: testNamespace,
			Name:      testRouteName,
		}, &targetRoute)
		if err != nil {
			return false, err
		}

		// if the status ingress slice is not populated by the ingress controller, try later
		if len(targetRoute.Status.Ingress) < 1 {
			return false, nil
		}
		return true, nil
	}); err != nil {
		t.Fatalf("Failed to retrieve the created route %s/%s: %v", testNamespace, testRouteName, err)
	}

	t.Logf("Target route ingress is %v", targetRoute.Status.Ingress)

	targetRouterCName := targetRoute.Status.Ingress[0].RouterCanonicalHostname
	if targetRouterCName == "" {
		t.Fatalf("Router's canonical name is empty %v", err)
	}
	t.Logf("Target router's CNAME is %v", targetRouterCName)

	// try all nameservers and fail only if all failed
	for _, nameSrv := range nameServers {
		t.Logf("Looking for DNS record in nameserver: %s", nameSrv)

		// verify dns records has been created for the route host.
		if err := wait.PollUntilContextTimeout(context.TODO(), common.DnsPollingInterval, common.DnsPollingTimeout, true, func(ctx context.Context) (done bool, err error) {
			cNameHost, err := lookupCNAME(testRouteHost, nameSrv)
			if err != nil {
				t.Logf("Waiting for DNS record: %s, error: %v", testRouteHost, err)
				return false, nil
			}
			if equalFQDN(cNameHost, targetRouterCName) {
				t.Log("DNS record found")
				return true, nil
			}
			return false, nil
		}); err != nil {
			t.Logf("Failed to verify that DNS has been correctly set.")
		} else {
			return
		}
	}
	t.Fatalf("All nameservers failed to verify that DNS has been correctly set.")
}

func TestExternalDNSRecordLifecycle(t *testing.T) {
	t.Log("Ensuring test namespace")
	err := common.KubeClient.Create(context.TODO(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}})
	if err != nil && !errors.IsAlreadyExists(err) {
		t.Fatalf("Failed to ensure namespace %s: %v", testNamespace, err)
	}

	t.Log("Creating credentials secret")
	credSecret := helper.makeCredentialsSecret(common.OperatorNamespace)
	err = common.KubeClient.Create(context.TODO(), credSecret)
	if err != nil {
		t.Fatalf("Failed to create credentials secret %s/%s: %v", credSecret.Namespace, credSecret.Name, err)
	}

	t.Log("Creating external dns instance")
	extDNS := helper.buildExternalDNS(testExtDNSName, hostedZoneID, hostedZoneDomain, credSecret)
	if err := common.KubeClient.Create(context.TODO(), &extDNS); err != nil {
		t.Fatalf("Failed to create external DNS %q: %v", testExtDNSName, err)
	}
	defer func() {
		_ = common.KubeClient.Delete(context.TODO(), &extDNS)
	}()

	// create a service of type LoadBalancer with the annotation targeted by the ExternalDNS resource
	t.Log("Creating source service")
	service := common.DefaultService(testServiceName, testNamespace)
	if err := common.KubeClient.Create(context.TODO(), service); err != nil {
		t.Fatalf("Failed to create test service %s/%s: %v", testNamespace, testServiceName, err)
	}
	defer func() {
		_ = common.KubeClient.Delete(context.TODO(), service)
	}()

	// Get the resolved service IPs of the load balancer
	_, serviceIPs, err := common.GetServiceIPs(context.TODO(), t, common.DnsPollingTimeout, types.NamespacedName{Name: testServiceName, Namespace: testNamespace})
	if err != nil {
		t.Fatalf("failed to get service IPs %s/%s: %v", testNamespace, testServiceName, err)
	}

	// try all nameservers and fail only if all failed
	for _, nameSrv := range nameServers {
		t.Logf("Looking for DNS record in nameserver: %s", nameSrv)

		// verify that the IPs of the record created by ExternalDNS match the IPs of loadbalancer obtained in the previous step.
		if err := wait.PollUntilContextTimeout(context.TODO(), common.DnsPollingInterval, common.DnsPollingTimeout, true, func(ctx context.Context) (done bool, err error) {
			expectedHost := fmt.Sprintf("%s.%s", testServiceName, hostedZoneDomain)
			ips, err := common.LookupARecord(expectedHost, nameSrv)
			if err != nil {
				t.Logf("Waiting for dns record: %s", expectedHost)
				return false, nil
			}
			gotIPs := make(map[string]struct{})
			for _, ip := range ips {
				gotIPs[ip] = struct{}{}
			}
			t.Logf("Got IPs: %v", gotIPs)

			// If all IPs of the loadbalancer are not present query again.
			if len(gotIPs) < len(serviceIPs) {
				return false, nil
			}
			// all expected IPs should be in the received IPs
			// but these 2 sets are not necessary equal
			for ip := range serviceIPs {
				if _, found := gotIPs[ip]; !found {
					return false, nil
				}
			}
			return true, nil
		}); err != nil {
			t.Logf("Failed to verify that DNS has been correctly set.")
		} else {
			return
		}
	}
	t.Fatalf("All nameservers failed to verify that DNS has been correctly set.")
}

// Test to verify the ExternalDNS should create the CNAME record for the OpenshiftRoute
// with multiple ingress controller deployed in Openshift.
// Route's host should resolve to the canonical name of the specified ingress controller.
func TestExternalDNSCustomIngress(t *testing.T) {
	testIngressNamespace := "test-extdns-openshift-route"
	t.Logf("Ensuring test namespace %s", testIngressNamespace)
	err := common.KubeClient.Create(context.TODO(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testIngressNamespace}})
	if err != nil && !errors.IsAlreadyExists(err) {
		t.Fatalf("Failed to ensure namespace %s: %v", testIngressNamespace, err)
	}

	openshiftRouterName := "external-dns"
	// ingress controllers are supposed to be created in the ingress operator namespace
	name := types.NamespacedName{Namespace: "openshift-ingress-operator", Name: openshiftRouterName}
	ingDomain := fmt.Sprintf("%s.%s", name.Name, hostedZoneDomain)
	t.Log("Create custom ingress controller")
	ing := newHostNetworkController(name, ingDomain)
	if err = common.KubeClient.Create(context.TODO(), ing); err != nil && !errors.IsAlreadyExists(err) {
		t.Fatalf("Failed to create ingresscontroller %s/%s: %v", name.Namespace, name.Name, err)
	}
	defer func() {
		_ = common.KubeClient.Delete(context.TODO(), ing)
	}()

	// secret is needed only for DNS providers which cannot get their credentials from CCO
	// namely Infobox, BlueCat
	t.Log("Creating credentials secret")
	credSecret := helper.makeCredentialsSecret(common.OperatorNamespace)
	err = common.KubeClient.Create(context.TODO(), credSecret)
	if err != nil {
		t.Fatalf("Failed to create credentials secret %s/%s: %v", credSecret.Namespace, credSecret.Name, err)
	}

	externalDnsServiceName := fmt.Sprintf("%s-source-as-openshift-route", testExtDNSName)
	t.Log("Creating external dns instance")
	extDNS := helper.buildOpenShiftExternalDNS(externalDnsServiceName, hostedZoneID, hostedZoneDomain, openshiftRouterName, credSecret)
	if err = common.KubeClient.Create(context.TODO(), &extDNS); err != nil && !errors.IsAlreadyExists(err) {
		t.Fatalf("Failed to create external DNS %q: %v", testExtDNSName, err)
	}
	defer func() {
		_ = common.KubeClient.Delete(context.TODO(), &extDNS)
	}()

	routeName := types.NamespacedName{Namespace: testIngressNamespace, Name: "external-dns-route"}
	host := fmt.Sprintf("app.%s", ingDomain)
	route := testRoute(routeName.Name, routeName.Namespace, host, testServiceName)
	t.Log("Creating test route")
	if err = common.KubeClient.Create(context.TODO(), route); err != nil {
		t.Fatalf("Failed to create route %s/%s: %v", routeName.Namespace, routeName.Name, err)
	}
	defer func() {
		_ = common.KubeClient.Delete(context.TODO(), route)
	}()

	canonicalName, err := fetchRouterCanonicalHostname(context.TODO(), t, routeName, ingDomain)
	if err != nil {
		t.Fatalf("Failed to get RouterCanonicalHostname for route %s/%s: %v", routeName.Namespace, routeName.Name, err)
	}
	t.Logf("CanonicalName: %s for the route: %s", canonicalName, routeName.Name)

	verifyCNAMERecordForOpenshiftRoute(context.TODO(), t, canonicalName, host)
}

func TestExternalDNSWithRouteV1Alpha1(t *testing.T) {
	t.Log("Ensuring test namespace")
	err := common.KubeClient.Create(context.TODO(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}})
	if err != nil && !errors.IsAlreadyExists(err) {
		t.Fatalf("Failed to ensure namespace %s: %v", testNamespace, err)
	}

	// secret is needed only for DNS providers which cannot get their credentials from CCO
	// namely Infobox, BlueCat
	t.Log("Creating credentials secret")
	credSecret := helper.makeCredentialsSecret(common.OperatorNamespace)
	err = common.KubeClient.Create(context.TODO(), credSecret)
	if err != nil {
		t.Fatalf("Failed to create credentials secret %s/%s: %v", credSecret.Namespace, credSecret.Name, err)
	}

	t.Log("Creating external dns instance with source type route")
	extDNS := helper.buildOpenShiftExternalDNSV1Alpha1(testExtDNSName, hostedZoneID, hostedZoneDomain, "", credSecret)
	if err := common.KubeClient.Create(context.TODO(), &extDNS); err != nil {
		t.Fatalf("Failed to create external DNS %q: %v", testExtDNSName, err)
	}
	defer func() {
		_ = common.KubeClient.Delete(context.TODO(), &extDNS)
	}()

	// create a route with the annotation targeted by the ExternalDNS resource
	t.Log("Creating source route")
	testRouteHost := "myroute." + hostedZoneDomain
	route := testRoute(testRouteName, testNamespace, testRouteHost, testServiceName)
	if err := common.KubeClient.Create(context.TODO(), route); err != nil {
		t.Fatalf("Failed to create test route %s/%s: %v", testNamespace, testRouteName, err)
	}
	defer func() {
		_ = common.KubeClient.Delete(context.TODO(), route)
	}()
	t.Logf("Created Route Host is %v", testRouteHost)

	// get the router canonical name
	var targetRoute routev1.Route
	if err := wait.PollUntilContextTimeout(context.TODO(), common.DnsPollingInterval, common.DnsPollingTimeout, true, func(ctx context.Context) (done bool, err error) {
		t.Log("Waiting for the route to be acknowledged by the router")
		err = common.KubeClient.Get(ctx, types.NamespacedName{
			Namespace: testNamespace,
			Name:      testRouteName,
		}, &targetRoute)
		if err != nil {
			return false, err
		}

		// if the status ingress slice is not populated by the ingress controller, try later
		if len(targetRoute.Status.Ingress) < 1 {
			return false, nil
		}
		return true, nil
	}); err != nil {
		t.Fatalf("Failed to retrieve the created route %s/%s: %v", testNamespace, testRouteName, err)
	}

	t.Logf("Target route ingress is %v", targetRoute.Status.Ingress)

	targetRouterCName := targetRoute.Status.Ingress[0].RouterCanonicalHostname
	if targetRouterCName == "" {
		t.Fatalf("Router's canonical name is empty %v", err)
	}
	t.Logf("Target router's CNAME is %v", targetRouterCName)

	// try all nameservers and fail only if all failed
	for _, nameSrv := range nameServers {
		t.Logf("Looking for DNS record in nameserver: %s", nameSrv)

		// verify dns records has been created for the route host.
		if err := wait.PollUntilContextTimeout(context.TODO(), common.DnsPollingInterval, common.DnsPollingTimeout, true, func(ctx context.Context) (done bool, err error) {
			cNameHost, err := lookupCNAME(testRouteHost, nameSrv)
			if err != nil {
				t.Logf("Waiting for DNS record: %s, error: %v", testRouteHost, err)
				return false, nil
			}
			if equalFQDN(cNameHost, targetRouterCName) {
				t.Log("DNS record found")
				return true, nil
			}
			return false, nil
		}); err != nil {
			t.Logf("Failed to verify that DNS has been correctly set.")
		} else {
			return
		}
	}
	t.Fatalf("All nameservers failed to verify that DNS has been correctly set.")
}

// TestExternalDNSSecretCredentialUpdate verifies that at first DNS records are not created when wrong secret is supplied.
// When the wrong secret is updated with the right values, DNS records are created.
func TestExternalDNSSecretCredentialUpdate(t *testing.T) {
	t.Log("Ensuring test namespace")
	testService := fmt.Sprintf("%s-credential-update", testServiceName)
	err := common.KubeClient.Create(context.TODO(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}})
	if err != nil && !errors.IsAlreadyExists(err) {
		t.Fatalf("Failed to ensure namespace %s: %v", testNamespace, err)
	}

	t.Log("Creating wrong credentials secret")
	credSecret := makeWrongCredentialsSecret(common.OperatorNamespace)
	err = common.KubeClient.Create(context.TODO(), credSecret)
	if err != nil {
		t.Fatalf("Failed to create credentials secret %s/%s: %v", credSecret.Namespace, credSecret.Name, err)
	}

	t.Log("Creating external dns instance")
	extDNS := helper.buildExternalDNS(testExtDNSName, hostedZoneID, hostedZoneDomain, credSecret)
	if err := common.KubeClient.Create(context.TODO(), &extDNS); err != nil {
		t.Fatalf("Failed to create external DNS %q: %v", testExtDNSName, err)
	}
	defer func() {
		_ = common.KubeClient.Delete(context.TODO(), &extDNS)
	}()

	// create a service of type LoadBalancer with the annotation targeted by the ExternalDNS resource
	t.Log("Creating source service")
	service := common.DefaultService(testService, testNamespace)
	if err := common.KubeClient.Create(context.TODO(), service); err != nil {
		t.Fatalf("Failed to create test service %s/%s: %v", testNamespace, testService, err)
	}
	defer func() {
		_ = common.KubeClient.Delete(context.TODO(), service)
	}()

	// Get the resolved service IPs of the load balancer
	_, serviceIPs, err := common.GetServiceIPs(context.TODO(), t, common.DnsPollingTimeout, types.NamespacedName{Name: testService, Namespace: testNamespace})
	if err != nil {
		t.Fatalf("failed to get service IPs %s/%s: %v", testNamespace, testServiceName, err)
	}

	dnsCheck := make(chan bool)
	go func() {
		// try all nameservers and fail only if all failed
		for _, nameSrv := range nameServers {
			t.Logf("Looking for DNS record in nameserver: %s", nameSrv)
			// verify that the IPs of the record created by ExternalDNS match the IPs of loadbalancer obtained in the previous step.
			if err := wait.PollUntilContextTimeout(context.TODO(), common.DnsPollingInterval, common.DnsPollingTimeout, true, func(ctx context.Context) (done bool, err error) {
				expectedHost := fmt.Sprintf("%s.%s", testService, hostedZoneDomain)
				ips, err := common.LookupARecord(expectedHost, nameSrv)
				if err != nil {
					t.Logf("Waiting for dns record: %s", expectedHost)
					return false, nil
				}
				gotIPs := make(map[string]struct{})
				for _, ip := range ips {
					gotIPs[ip] = struct{}{}
				}
				t.Logf("Got IPs: %v", gotIPs)

				// If all IPs of the loadbalancer are not present query again.
				if len(gotIPs) < len(serviceIPs) {
					t.Logf("Expected %d IPs, but got %d, retrying...", len(serviceIPs), len(gotIPs))
					return false, nil
				}
				// all expected IPs should be in the received IPs
				// but these 2 sets are not necessary equal
				for ip := range serviceIPs {
					if _, found := gotIPs[ip]; !found {
						return false, nil
					}
				}
				return true, nil
			}); err != nil {
				t.Logf("Failed to verify that DNS has been correctly set.")
			} else {
				dnsCheck <- true
				return
			}
		}
		dnsCheck <- false
	}()

	t.Logf("Updating credentials secret")
	credSecret.Data = helper.makeCredentialsSecret(common.OperatorNamespace).Data
	err = common.KubeClient.Update(context.TODO(), credSecret)
	if err != nil {
		t.Fatalf("Failed to update credentials secret %s/%s: %v", credSecret.Namespace, credSecret.Name, err)
	}
	t.Logf("Credentials secret updated successfully")

	if resolved := <-dnsCheck; !resolved {
		t.Fatal("All nameservers failed to verify that DNS has been correctly set.")
	}
}

func TestExternalDNSSyncInterval(t *testing.T) {
	const (
		extDNSName               = "test-extdns-interval"
		intervalSeconds    int32 = 120
		syncLogMessage           = "All records are already up to date"
		minObservedSyncGap       = 115 * time.Second
		maxObservedSyncGap       = 125 * time.Second
		deploymentTimeout        = 3 * time.Minute
		logCheckTimeout          = 6 * time.Minute
	)
	logTimestampPattern := regexp.MustCompile(`time="([^"]+)"`)

	t.Log("Creating credentials secret")
	credSecret := helper.makeCredentialsSecret(common.OperatorNamespace)
	if err := common.KubeClient.Create(context.TODO(), credSecret); err != nil {
		t.Fatalf("Failed to create credentials secret %s/%s: %v", credSecret.Namespace, credSecret.Name, err)
	}
	defer func() {
		if err := common.KubeClient.Delete(context.TODO(), credSecret); err != nil && !errors.IsNotFound(err) {
			t.Errorf("Failed to delete credentials secret %s/%s: %v", credSecret.Namespace, credSecret.Name, err)
		}
	}()

	t.Log("Creating external dns instance with intervalSeconds")
	extDNS := helper.buildOpenShiftExternalDNS(extDNSName, hostedZoneID, hostedZoneDomain, "", credSecret)
	extDNS.Spec.IntervalSeconds = intervalSeconds
	if err := common.KubeClient.Create(context.TODO(), &extDNS); err != nil {
		t.Fatalf("Failed to create external DNS %q: %v", extDNSName, err)
	}
	defer func() {
		if err := common.KubeClient.Delete(context.TODO(), &extDNS); err != nil && !errors.IsNotFound(err) {
			t.Errorf("Failed to delete external DNS %q: %v", extDNSName, err)
		}
	}()

	deploymentKey := types.NamespacedName{
		Namespace: common.OperatorNamespace,
		Name:      fmt.Sprintf("external-dns-%s", extDNSName),
	}
	intervalArg := fmt.Sprintf("--interval=%ds", intervalSeconds)

	t.Logf("Waiting for operand deployment %s with %s", deploymentKey, intervalArg)
	var containerName string
	if err := wait.PollUntilContextTimeout(context.TODO(), common.DnsPollingInterval, deploymentTimeout, true, func(ctx context.Context) (bool, error) {
		deployment := &appsv1.Deployment{}
		if err := common.KubeClient.Get(ctx, deploymentKey, deployment); err != nil {
			t.Logf("Operand deployment not created yet: %v", err)
			return false, nil
		}
		if deployment.Status.AvailableReplicas < 1 {
			t.Log("Operand deployment is not available yet")
			return false, nil
		}

		for _, container := range deployment.Spec.Template.Spec.Containers {
			if !strings.HasPrefix(container.Name, "external-dns") {
				continue
			}
			if containsContainerArg(container.Args, intervalArg) {
				containerName = container.Name
				return true, nil
			}
		}
		return false, fmt.Errorf("%q was not found", intervalArg)
	}); err != nil {
		t.Fatalf("Operand deployment did not get expected interval arg: %v", err)
	}

	t.Logf("Verifying sync interval from operand logs in %s", deploymentKey.Namespace)
	if err := wait.PollUntilContextTimeout(context.TODO(), common.DnsPollingInterval, logCheckTimeout, true, func(ctx context.Context) (bool, error) {
		list := &corev1.PodList{}
		if err := common.KubeClient.List(ctx, list,
			client.InNamespace(deploymentKey.Namespace),
			client.MatchingLabels{
				"app.kubernetes.io/name":     "external-dns",
				"app.kubernetes.io/instance": extDNSName,
			},
		); err != nil {
			t.Logf("Failed to list pods: %v", err)
			return false, nil
		}
		var podName string
		for i := range list.Items {
			if list.Items[i].Status.Phase == corev1.PodRunning {
				podName = list.Items[i].Name
				break
			}
		}
		if podName == "" {
			t.Log("Operand pod is not running yet")
			return false, nil
		}

		timestamps, err := collectSyncTimestamps(ctx, deploymentKey.Namespace, podName, containerName, syncLogMessage, logTimestampPattern)
		if err != nil {
			t.Logf("Failed to read pod logs: %v", err)
			return false, nil
		}
		if len(timestamps) < 2 {
			t.Logf("Waiting for at least 2 sync log entries, got %d", len(timestamps))
			return false, nil
		}

		prev := timestamps[len(timestamps)-2]
		curr := timestamps[len(timestamps)-1]
		gap := curr.Sub(prev)
		t.Logf("Observed sync gap between %s and %s: %s", prev.Format(time.RFC3339), curr.Format(time.RFC3339), gap)
		if gap < minObservedSyncGap || gap > maxObservedSyncGap {
			t.Logf("Sync gap %s outside expected range [%s, %s]; waiting for another cycle", gap, minObservedSyncGap, maxObservedSyncGap)
			return false, nil
		}
		return true, nil
	}); err != nil {
		t.Fatalf("Failed to verify sync interval from operand logs: %v", err)
	}
}

// TestExternalDNSClusterRoles verifies that the externaldns-editor and
// externaldns-viewer ClusterRoles deployed with the operator grant the
// expected permissions on the ExternalDNS resources: the editor can
// create, update and delete ExternalDNS instances, while the viewer can
// only read them.
func TestExternalDNSClusterRoles(t *testing.T) {
	ctx := context.TODO()

	for _, tc := range []struct {
		binding string
		role    string
		user    string
	}{
		{"externaldns-viewer-e2e", "externaldns-viewer", rbacTestViewerUser},
		{"externaldns-editor-e2e", "externaldns-editor", rbacTestEditorUser},
	} {
		crb := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: tc.binding},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: tc.user}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: tc.role},
		}
		if err := common.KubeClient.Create(ctx, crb); err != nil && !errors.IsAlreadyExists(err) {
			t.Fatalf("Failed to create ClusterRoleBinding %s: %v", tc.binding, err)
		}
		defer func() {
			if err := common.KubeClient.Delete(ctx, crb); err != nil && !errors.IsNotFound(err) {
				t.Logf("Failed to delete ClusterRoleBinding %s: %v", tc.binding, err)
			}
		}()
	}

	editor := impersonatingClient(t, rbacTestEditorUser)
	viewer := impersonatingClient(t, rbacTestViewerUser)

	// clean up any leftover objects from a previous failed run, and make sure
	// both objects are removed even when the test fails midway
	defer func() {
		_ = common.KubeClient.Delete(ctx, minimalExternalDNS(rbacTestExtDNSName))
		_ = common.KubeClient.Delete(ctx, minimalExternalDNS(rbacTestExtDNSName+"-viewer"))
	}()
	if err := common.KubeClient.Delete(ctx, minimalExternalDNS(rbacTestExtDNSName)); err != nil && !errors.IsNotFound(err) {
		t.Fatalf("Failed to clean up ExternalDNS %s from a previous run: %v", rbacTestExtDNSName, err)
	}

	waitForAuthorization(ctx, t, editor, viewer)

	extDNS := minimalExternalDNS(rbacTestExtDNSName)
	if err := editor.Create(ctx, extDNS); err != nil {
		t.Fatalf("Failed to create ExternalDNS as user bound to the externaldns-editor ClusterRole: %v", err)
	}

	var fetched operatorv1beta1.ExternalDNS
	if err := viewer.Get(ctx, client.ObjectKey{Name: rbacTestExtDNSName}, &fetched); err != nil {
		t.Errorf("Failed to get ExternalDNS as user bound to the externaldns-viewer ClusterRole: %v", err)
	}

	if err := viewer.Create(ctx, minimalExternalDNS(rbacTestExtDNSName+"-viewer")); !errors.IsForbidden(err) {
		t.Errorf("Expected forbidden error when creating ExternalDNS as user bound to the externaldns-viewer ClusterRole, got: %v", err)
	}
	if err := viewer.Delete(ctx, &fetched); !errors.IsForbidden(err) {
		t.Errorf("Expected forbidden error when deleting ExternalDNS as user bound to the externaldns-viewer ClusterRole, got: %v", err)
	}

	patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"zones":["example.com."]}}`))
	if err := editor.Patch(ctx, &fetched, patch); err != nil {
		t.Errorf("Failed to update ExternalDNS as user bound to the externaldns-editor ClusterRole: %v", err)
	}
	if err := editor.Delete(ctx, &fetched); err != nil {
		t.Errorf("Failed to delete ExternalDNS as user bound to the externaldns-editor ClusterRole: %v", err)
	}
}

// HELPER FUNCTIONS

func containsContainerArg(args []string, expected string) bool {
	for _, arg := range args {
		if arg == expected {
			return true
		}
	}
	return false
}

func collectSyncTimestamps(ctx context.Context, namespace, podName, containerName, syncLogMessage string, logTimestampPattern *regexp.Regexp) ([]time.Time, error) {
	opts := &corev1.PodLogOptions{
		Container: containerName,
		Follow:    false,
	}
	readCloser, err := common.KubeClientSet.CoreV1().Pods(namespace).GetLogs(podName, opts).Stream(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = readCloser.Close()
	}()

	return parseSyncTimestamps(readCloser, syncLogMessage, logTimestampPattern)
}

func parseSyncTimestamps(r io.Reader, syncLogMessage string, logTimestampPattern *regexp.Regexp) ([]time.Time, error) {
	var timestamps []time.Time
	scanner := bufio.NewScanner(r)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 1024*1024)

	for scanner.Scan() {
		line := scanner.Text()
		if !strings.Contains(line, syncLogMessage) {
			continue
		}
		matches := logTimestampPattern.FindStringSubmatch(line)
		if len(matches) != 2 {
			continue
		}
		ts, err := time.Parse(time.RFC3339Nano, matches[1])
		if err != nil {
			ts, err = time.Parse(time.RFC3339, matches[1])
			if err != nil {
				continue
			}
		}
		timestamps = append(timestamps, ts)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return timestamps, nil
}

func verifyCNAMERecordForOpenshiftRoute(ctx context.Context, t *testing.T, canonicalName, host string) {
	// try all nameservers and fail only if all failed
	recordExist := false
	for _, nameSrv := range nameServers {
		t.Logf("Looking for cname record in nameserver: %s", nameSrv)
		if err := wait.PollUntilContextTimeout(ctx, common.DnsPollingInterval, common.DnsPollingTimeout, true, func(ctx context.Context) (done bool, err error) {
			cname, err := lookupCNAME(host, nameSrv)
			if err != nil {
				t.Logf("Cname lookup failed for nameserver: %s , error: %v", nameSrv, err)
				return false, nil
			}
			if strings.Contains(cname, canonicalName) {
				recordExist = true
				return true, nil
			}
			return false, nil
		}); err != nil {
			t.Logf("Failed to verify host record with CNAME Record")
		}
	}

	if !recordExist {
		t.Fatalf("CNAME record not found in any name server")
	}
}

func fetchRouterCanonicalHostname(ctx context.Context, t *testing.T, routeName types.NamespacedName, routerDomain string) (string, error) {
	route := routev1.Route{}
	canonicalName := ""
	if err := wait.PollUntilContextTimeout(ctx, common.DnsPollingInterval, common.DnsPollingTimeout, true, func(ctx context.Context) (done bool, err error) {
		err = common.KubeClient.Get(ctx, types.NamespacedName{
			Namespace: routeName.Namespace,
			Name:      routeName.Name,
		}, &route)
		if err != nil {
			return false, err
		}
		if len(route.Status.Ingress) < 1 {
			t.Logf("No ingress found in route, retrying..")
			return false, nil
		}

		for _, ingress := range route.Status.Ingress {
			if strings.Contains(ingress.RouterCanonicalHostname, routerDomain) {
				if ingressConditionHasStatus(ingress, routev1.RouteAdmitted, corev1.ConditionTrue) {
					canonicalName = ingress.RouterCanonicalHostname
					return true, nil
				}
				t.Logf("Router didn't admit the route, retrying..")
				return false, nil
			}
		}
		t.Logf("Unable to fetch the canonicalHostname, retrying..")
		return false, nil
	}); err != nil {
		return "", err
	}
	return canonicalName, nil
}

func ingressConditionHasStatus(ingress routev1.RouteIngress, condition routev1.RouteIngressConditionType, status corev1.ConditionStatus) bool {
	for _, c := range ingress.Conditions {
		if condition == c.Type {
			return c.Status == status
		}
	}
	return false
}

func makeWrongCredentialsSecret(namespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("wrong-credentials-%s", randomString(16)),
			Namespace: namespace,
		},
		Data: map[string][]byte{
			"wrong_credentials": []byte("wrong_access"),
		},
	}
}

// impersonatingClient returns a client that issues requests as the given user,
// which allows exercising the permissions granted to it via ClusterRoleBindings.
func impersonatingClient(t *testing.T, username string) client.Client {
	t.Helper()
	cfg, err := config.GetConfig()
	if err != nil {
		t.Fatalf("Failed to load kubeconfig: %v", err)
	}
	cfg = rest.CopyConfig(cfg)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: username}
	cl, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatalf("Failed to create client impersonating user %q: %v", username, err)
	}
	return cl
}

func minimalExternalDNS(name string) *operatorv1beta1.ExternalDNS {
	return &operatorv1beta1.ExternalDNS{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: operatorv1beta1.ExternalDNSSpec{
			Provider: operatorv1beta1.ExternalDNSProvider{Type: operatorv1beta1.ProviderTypeAWS},
			Source: operatorv1beta1.ExternalDNSSource{
				ExternalDNSSourceUnion: operatorv1beta1.ExternalDNSSourceUnion{
					Type: operatorv1beta1.SourceTypeRoute,
				},
				HostnameAnnotationPolicy: operatorv1beta1.HostnameAnnotationPolicyIgnore,
			},
		},
	}
}

// waitForAuthorization polls SelfSubjectAccessReviews as the impersonated
// users until the RBAC authorizer observes the ClusterRoleBindings created
// by the test, so that the first permission assertion cannot race the
// bindings' propagation.
func waitForAuthorization(ctx context.Context, t *testing.T, editor, viewer client.Client) {
	t.Helper()
	checks := []struct {
		cl   client.Client
		verb string
	}{
		{editor, "create"},
		{viewer, "get"},
	}
	if err := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		for _, check := range checks {
			sar := &authorizationv1.SelfSubjectAccessReview{
				Spec: authorizationv1.SelfSubjectAccessReviewSpec{
					ResourceAttributes: &authorizationv1.ResourceAttributes{
						Group:    "externaldns.olm.openshift.io",
						Resource: "externaldnses",
						Verb:     check.verb,
					},
				},
			}
			if err := check.cl.Create(ctx, sar); err != nil {
				return false, err
			}
			if !sar.Status.Allowed {
				return false, nil
			}
		}
		return true, nil
	}); err != nil {
		t.Fatalf("Timed out waiting for the ClusterRoleBindings to be observed by the RBAC authorizer: %v", err)
	}
}
