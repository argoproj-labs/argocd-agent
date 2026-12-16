// Copyright 2025 The argocd-agent Authors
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

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/argoproj-labs/argocd-agent/cmd/cmdutil"
	agentcluster "github.com/argoproj-labs/argocd-agent/internal/argocd/cluster"
	"github.com/argoproj-labs/argocd-agent/internal/config"
	"github.com/argoproj-labs/argocd-agent/internal/issuer"
	"github.com/argoproj-labs/argocd-agent/internal/kube"
	"github.com/argoproj-labs/argocd-agent/internal/session"
	"github.com/argoproj-labs/argocd-agent/internal/tlsutil"
	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/db"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

func NewAgentCommand() *cobra.Command {
	command := &cobra.Command{
		Short:   "Inspect and manage agent configuration",
		Use:     "agent",
		Aliases: []string{"agents"},
		Run: func(cmd *cobra.Command, args []string) {
			_ = cmd.Help()
			os.Exit(1)
		},
		GroupID: "config",
	}
	command.AddCommand(NewAgentCreateCommand())
	command.AddCommand(NewAgentListCommand())
	command.AddCommand(NewAgentInspectCommand())
	command.AddCommand(NewAgentPrintTLSCommand())
	command.AddCommand(NewAgentReconfigureCommand())
	return command
}

func generateAgentClientCert(agentName string, clt *kube.KubernetesClient, validityDays int, opts tlsutil.KeyGenOptions) (clientCert string, clientKey string, caData string, err error) {
	ctx := context.Background()

	// Our CA certificate is stored in a secret
	tlsCert, err := tlsutil.TLSCertFromSecret(ctx, clt.Clientset, principalCfg.Namespace, config.SecretNamePrincipalCA)
	if err != nil {
		err = fmt.Errorf("could not read CA secret: %w", err)
		return
	}

	signerCert, err := x509.ParseCertificate(tlsCert.Certificate[0])
	if err != nil {
		err = fmt.Errorf("could not parse CA certificate: %w", err)
		return
	}

	if err = tlsutil.ValidateLeafValidityDays(signerCert, validityDays); err != nil {
		err = fmt.Errorf("invalid certificate validity: %w", err)
		return
	}

	// Generate a client cert and sign it using the CA's cert and key
	clientCert, clientKey, err = tlsutil.GenerateClientCertificate(agentName, signerCert, tlsCert.PrivateKey, validityDays, opts)
	if err != nil {
		err = fmt.Errorf("could not create client cert: %w", err)
		return
	}

	// We need to re-encode the CA's public certificate back to PEM.
	// It's a little stupid, because it is stored in the secret as
	// PEM already, but the tls.Certificate contains only RAW byte.
	caData, err = tlsutil.CertDataToPEM(tlsCert.Certificate[0])
	if err != nil {
		err = fmt.Errorf("could not encode CA cert to PEM: %w", err)
		return
	}

	return
}

// issueAgentResourceProxyToken reads the principal's JWT signing key and issues a
// resource proxy bearer token identifying agentName.
func issueAgentResourceProxyToken(ctx context.Context, clt *kube.KubernetesClient, agentName, jwtKeyPath string) (string, error) {
	var signingKey issuer.JwtIssuerOption
	if jwtKeyPath != "" {
		signingKey = issuer.WithRSAPrivateKeyFromFile(jwtKeyPath)
	} else {
		jwtKey, err := tlsutil.JWTSigningKeyFromSecret(ctx, clt.Clientset, principalCfg.Namespace, config.SecretNameJWT)
		if err != nil {
			return "", fmt.Errorf("could not read JWT signing key: %w", err)
		}
		signingKey = issuer.WithRSAPrivateKey(jwtKey)
	}
	iss, err := issuer.NewIssuer(issuer.PrincipalIssuerName, signingKey)
	if err != nil {
		return "", fmt.Errorf("could not create JWT issuer: %w", err)
	}
	token, err := iss.IssueResourceProxyToken(agentName)
	if err != nil {
		return "", fmt.Errorf("could not issue resource proxy token: %w", err)
	}
	return token, nil
}

type clusterConfigField struct {
	name  string
	value json.RawMessage
}

// Argo CD decodes case-insensitive and repeated fields in document order.
type clusterConfigFields []clusterConfigField

func (fields *clusterConfigFields) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	start, err := dec.Token()
	if err != nil {
		return err
	}
	if start == nil {
		return nil // null leaves an existing TLS struct unchanged.
	}
	if start != json.Delim('{') {
		return fmt.Errorf("expected a cluster config object")
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}
		field := clusterConfigField{name: key.(string)}
		if err := dec.Decode(&field.value); err != nil {
			return err
		}
		*fields = append(*fields, field)
	}
	return nil
}

func (fields *clusterConfigFields) replace(name string, value json.RawMessage) {
	kept := slices.DeleteFunc(*fields, func(field clusterConfigField) bool {
		return strings.EqualFold(field.name, name)
	})
	*fields = append(kept, clusterConfigField{name: name, value: value})
}

func (fields clusterConfigFields) withUpdates(updates map[string]any) (json.RawMessage, error) {
	for name, value := range updates {
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		fields.replace(name, raw)
	}

	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, field := range fields {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, _ := json.Marshal(field.name)
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(field.value)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// mergeClusterConfig updates the supplied fields while preserving the rest of the config JSON.
func mergeClusterConfig(data []byte, updates, tlsUpdates map[string]any) (json.RawMessage, error) {
	var fields clusterConfigFields
	if len(data) != 0 {
		if err := json.Unmarshal(data, &fields); err != nil {
			return nil, err
		}
	}
	if len(tlsUpdates) != 0 {
		var tlsFields clusterConfigFields
		for _, field := range fields {
			if strings.EqualFold(field.name, "tlsClientConfig") {
				if err := json.Unmarshal(field.value, &tlsFields); err != nil {
					return nil, err
				}
			}
		}
		tls, err := tlsFields.withUpdates(tlsUpdates)
		if err != nil {
			return nil, err
		}
		fields.replace("tlsClientConfig", tls)
	}
	return fields.withUpdates(updates)
}

// parseSecretRef parses a secret reference in the format "namespace/name" or "name".
// If no namespace is specified, the default namespace is used.
func parseSecretRef(secretRef, defaultNamespace string) (namespace, name string) {
	parts := strings.SplitN(secretRef, "/", 2)
	if len(parts) == 2 {
		if parts[0] == "" {
			return defaultNamespace, parts[1]
		}
		return parts[0], parts[1]
	}
	return defaultNamespace, secretRef
}

// readTLSFromExistingSecrets reads TLS certificate, key and CA data from existing secrets.
// The TLS secret should contain keys tls.crt and tls.key.
// The CA secret should contain the key ca.crt.
// Secret references can be in the format "namespace/name" or just "name" (uses principal namespace).
// With no references, it reads the shared client certificate and its CA using the self-registration defaults.
func readTLSFromExistingSecrets(ctx context.Context, clt *kube.KubernetesClient, tlsSecretRef, caSecretRef string) (clientCert string, clientKey string, caData string, err error) {
	if tlsSecretRef == "" && caSecretRef == "" {
		clientCert, clientKey, caData, err = agentcluster.ReadClientCertFromSecret(ctx, clt.Clientset, principalCfg.Namespace, config.SecretNameSharedClientCert)
		if err != nil {
			return
		}
		if _, err = tls.X509KeyPair([]byte(clientCert), []byte(clientKey)); err != nil {
			err = fmt.Errorf("invalid TLS certificate/key pair in secret %s/%s: %w", principalCfg.Namespace, config.SecretNameSharedClientCert, err)
		}
		return
	}

	// Parse secret references to extract namespace and name
	tlsNamespace, tlsSecretName := parseSecretRef(tlsSecretRef, principalCfg.Namespace)
	caNamespace, caSecretName := parseSecretRef(caSecretRef, principalCfg.Namespace)

	// Read TLS certificate and key from the TLS secret
	tlsSecret, err := clt.Clientset.CoreV1().Secrets(tlsNamespace).Get(ctx, tlsSecretName, metav1.GetOptions{})
	if err != nil {
		err = fmt.Errorf("could not read TLS secret %s/%s: %w", tlsNamespace, tlsSecretName, err)
		return
	}

	certData, ok := tlsSecret.Data["tls.crt"]
	if !ok {
		err = fmt.Errorf("TLS secret %s/%s does not contain key 'tls.crt'", tlsNamespace, tlsSecretName)
		return
	}
	keyData, ok := tlsSecret.Data["tls.key"]
	if !ok {
		err = fmt.Errorf("TLS secret %s/%s does not contain key 'tls.key'", tlsNamespace, tlsSecretName)
		return
	}

	// Validate that the certificate and key form a valid pair
	_, err = tls.X509KeyPair(certData, keyData)
	if err != nil {
		err = fmt.Errorf("invalid TLS certificate/key pair in secret %s/%s: %w", tlsNamespace, tlsSecretName, err)
		return
	}

	// Read CA certificate from the CA secret
	caSecret, err := clt.Clientset.CoreV1().Secrets(caNamespace).Get(ctx, caSecretName, metav1.GetOptions{})
	if err != nil {
		err = fmt.Errorf("could not read CA secret %s/%s: %w", caNamespace, caSecretName, err)
		return
	}

	caCertData, ok := caSecret.Data["ca.crt"]
	if !ok {
		err = fmt.Errorf("CA secret %s/%s does not contain key 'ca.crt'", caNamespace, caSecretName)
		return
	}

	clientCert = string(certData)
	clientKey = string(keyData)
	caData = string(caCertData)

	return
}

func NewAgentCreateCommand() *cobra.Command {
	var (
		rpServer      string
		addLabels     []string
		tlsFromSecret string
		caFromSecret  string
		jwtKeyPath    string
	)
	command := &cobra.Command{
		Short: "Create a new agent configuration",
		Use:   "create <agent_name>",
		Run: func(c *cobra.Command, args []string) {
			if len(args) != 1 {
				_ = c.Help()
				os.Exit(1)
			}
			agentName := args[0]
			ctx := context.TODO()

			// Validate that both --tls-from-secret and --ca-from-secret are provided together
			if (tlsFromSecret != "" && caFromSecret == "") || (tlsFromSecret == "" && caFromSecret != "") {
				cmdutil.Fatal("Both --tls-from-secret and --ca-from-secret must be provided together")
			}

			// A set of labels for the cluster secret
			labels := make(map[string]string)
			if len(addLabels) > 0 {
				var err error
				labels, err = labelSliceToMap(addLabels)
				if err != nil {
					cmdutil.Fatal("%v", err)
				}
			}

			// The agent's name will be persisted as a label
			labels[agentcluster.LabelKeyClusterAgentMapping] = agentName

			serverURL, err := serverURL(rpServer, agentName)
			if err != nil {
				cmdutil.Fatal("%v", err)
			}

			clt, err := kube.NewKubernetesClientFromConfig(ctx, principalCfg.Namespace, "", principalCfg.KubeContext)
			if err != nil {
				cmdutil.Fatal("Could not create Kubernetes client: %v", err)
			}

			// Make sure the cluster secret doesn't exist yet
			_, err = clt.Clientset.CoreV1().Secrets(principalCfg.Namespace).Get(ctx, clusterSecretName(agentName), metav1.GetOptions{})
			if err != nil && !errors.IsNotFound(err) {
				cmdutil.Fatal("Reading cluster secret: %s", err)
			} else if err == nil {
				cmdutil.Fatal("Agent %s exists.", agentName)
			}

			// Make sure no other cluster secret uses the agent's name as its cluster name
			if err := checkClusterNameConflict(ctx, clt.Clientset, principalCfg.Namespace, agentName); err != nil {
				cmdutil.Fatal("%v", err)
			}

			clientCert, clientKey, caData, err := readTLSFromExistingSecrets(ctx, clt, tlsFromSecret, caFromSecret)
			if err != nil {
				cmdutil.Fatal("%v", err)
			}

			bearerToken, err := issueAgentResourceProxyToken(ctx, clt, agentName, jwtKeyPath)
			if err != nil {
				cmdutil.Fatal("%v", err)
			}

			// Construct Argo CD cluster configuration
			clus := &v1alpha1.Cluster{
				Server: serverURL,
				Name:   agentName,
				Labels: labels,
				// Skip ArgoCD Application Controller reconciliation for this cluster.
				// Available in ArgoCD v3.4+
				Annotations: map[string]string{
					common.AnnotationKeyAppSkipReconcile: "true",
				},
				Config: v1alpha1.ClusterConfig{
					BearerToken: bearerToken,
					TLSClientConfig: v1alpha1.TLSClientConfig{
						CertData: []byte(clientCert),
						KeyData:  []byte(clientKey),
						CAData:   []byte(caData),
					},
				},
			}

			// Then, store this cluster configuration in a secret.
			sec := &v1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterSecretName(agentName),
					Namespace: principalCfg.Namespace,
				},
			}
			err = agentcluster.ClusterToSecret(clus, sec)
			if err != nil {
				cmdutil.Fatal("Could not convert cluster to secret: %v", err)
			}
			_, err = clt.Clientset.CoreV1().Secrets(principalCfg.Namespace).Create(ctx, sec, metav1.CreateOptions{})
			if err != nil {
				cmdutil.Fatal("Could not create cluster secret: %v", err)
			}
			fmt.Printf("Agent %s created\n", agentName)
		},
	}
	command.Flags().StringVar(&rpServer, "resource-proxy-server", "argocd-agent-resource-proxy:9090", "Address of principal's resource-proxy")
	command.Flags().StringSliceVarP(&addLabels, "label", "l", []string{}, "Additional labels for the agent")
	command.Flags().StringVar(&tlsFromSecret, "tls-from-secret", "", "Name of an existing secret containing TLS certificate and key (keys: tls.crt, tls.key). Format: [namespace/]name")
	command.Flags().StringVar(&caFromSecret, "ca-from-secret", "", "Name of an existing secret containing CA certificate (key: ca.crt). Format: [namespace/]name")
	command.Flags().StringVar(&jwtKeyPath, "jwt-key", "", "Path to the principal's PEM-encoded PKCS#8 RSA signing key (defaults to the "+config.SecretNameJWT+" Secret)")
	return command
}

func NewAgentListCommand() *cobra.Command {
	var labelSelector []string
	command := &cobra.Command{
		Short: "List configured agents",
		Use:   "list",
		Run: func(cmd *cobra.Command, args []string) {
			ctx := context.TODO()
			labelSelector = append(labelSelector, agentcluster.LabelKeyClusterAgentMapping)
			clt, err := kube.NewKubernetesClientFromConfig(ctx, principalCfg.Namespace, "", principalCfg.KubeContext)
			if err != nil {
				cmdutil.Fatal("Could not create Kubernetes client: %v", err)
			}
			agentList, err := clt.Clientset.CoreV1().Secrets(principalCfg.Namespace).List(ctx, metav1.ListOptions{
				LabelSelector: strings.Join(labelSelector, ","),
			})
			if err != nil {
				cmdutil.Fatal("Could not list secrets: %v", err)
			}
			if len(agentList.Items) == 0 {
				fmt.Printf("No agents found.\n")
				os.Exit(1)
			}
			for _, s := range agentList.Items {
				fmt.Printf("%s\n", strings.TrimPrefix(s.Name, "cluster-"))
			}
		},
	}
	command.Flags().StringSliceVarP(&labelSelector, "label", "l", []string{}, "Only list agents matching label")
	return command
}

func NewAgentInspectCommand() *cobra.Command {
	var outputFormat string
	command := &cobra.Command{
		Short:   "Inspect agent configuration",
		Use:     "inspect",
		Aliases: []string{"show"},
		Run: func(cmd *cobra.Command, args []string) {
			if len(args) != 1 {
				_ = cmd.Help()
				os.Exit(1)
			}
			type clusterOut struct {
				ServerAddr     string    `yaml:"server" json:"server" text:"Server address"`
				Name           string    `yaml:"name" json:"name" text:"Server name"`
				NotValidBefore time.Time `yaml:"notValidBefore" json:"notValidBefore" text:"Not valid before"`
				NotValidAfter  time.Time `yaml:"notValidAfter" json:"notValidAfter" text:"Not valid after"`
				Fingerprint    string    `yaml:"fingerprint" json:"fingerprint" text:"Fingerprint (SHA-256)"`
			}
			agentName := args[0]
			argoCluster, err := loadClusterSecret(agentName)
			if err != nil {
				cmdutil.Fatal("Unable to load agent configuration: %v", err)
			} else if argoCluster == nil {
				cmd.PrintErrf("No such agent configured: %s\n", agentName)
				os.Exit(1)
			}
			cert, err := tls.X509KeyPair(argoCluster.Config.CertData, argoCluster.Config.KeyData)
			if err != nil {
				cmdutil.Fatal("Not a valid certificate: %v", err)
			}

			if len(cert.Certificate) == 0 {
				cmdutil.Fatal("Certificate chain is empty")
			}
			if len(cert.Certificate) > 1 {
				cmdutil.Fatal("Certificate chain contains %d entries, but only 1 is expected. Please ensure the secret contains a single certificate.", len(cert.Certificate))
			}
			certObj, parseErr := x509.ParseCertificate(cert.Certificate[0])
			if parseErr != nil {
				cmdutil.Fatal("Could not parse certificate: %v", parseErr)
			}

			cluster := &clusterOut{
				ServerAddr:     argoCluster.Server,
				Name:           argoCluster.Name,
				NotValidAfter:  cert.Leaf.NotAfter,
				NotValidBefore: cert.Leaf.NotBefore,
				Fingerprint:    tlsutil.CertificateFingerprint(certObj),
			}
			var out []byte
			switch strings.ToLower(outputFormat) {
			case "json":
				out, err = json.MarshalIndent(cluster, "", " ")
				out = append(out, '\n')
			case "yaml":
				out, err = yaml.Marshal(cluster)
			case "text":
				bb := &bytes.Buffer{}
				tw := tabwriter.NewWriter(bb, 0, 0, 2, ' ', 0)
				err = cmdutil.StructToTabwriter(cluster, tw)
				tw.Flush()
				out = bb.Bytes()
			default:
				cmdutil.Fatal("Unknown output format: %s", outputFormat)
			}
			if err != nil {
				cmdutil.Fatal("%v", err)
			}
			fmt.Print(string(out))
		},
	}
	command.Flags().StringVarP(&outputFormat, "output", "o", "json", "Output format (json, yaml or text)")
	return command
}

func NewAgentPrintTLSCommand() *cobra.Command {
	var printWhat string
	command := &cobra.Command{
		Short:   "Print a TLS asset of an agent to stdout",
		Use:     "print-tls",
		Aliases: []string{"dump-tls"},
		Run: func(cmd *cobra.Command, args []string) {
			if len(args) != 1 {
				_ = cmd.Help()
				os.Exit(1)
			}
			agentName := args[0]
			clus, err := loadClusterSecret(agentName)
			if err != nil {
				cmdutil.Fatal("Error loading cluster: %v", err)
			} else if clus == nil {
				cmd.Printf("Agent '%s' is not configured.\n", agentName)
				os.Exit(1)
			}

			assetData, err := clusterTLSAsset(clus, printWhat)
			if err != nil {
				cmdutil.Fatal("%v", err)
			}
			fmt.Print(string(assetData))
		},
	}

	command.Flags().StringVarP(&printWhat, "type", "t", "cert", "Type of asset to print (cert, key, or ca)")
	return command
}

func clusterTLSAsset(clus *v1alpha1.Cluster, assetType string) ([]byte, error) {
	switch strings.ToLower(assetType) {
	case "cert":
		return clus.Config.CertData, nil
	case "key":
		return clus.Config.KeyData, nil
	case "ca":
		return clus.Config.CAData, nil
	default:
		return nil, fmt.Errorf("unknown TLS asset type %q; expected one of cert, key, or ca", assetType)
	}
}

func NewAgentReconfigureCommand() *cobra.Command {
	var (
		rpServerAddr      string
		rpUsername        string
		rpPassword        string
		reissueClientCert bool
		reissueToken      bool
		jwtKeyPath        string
		days              int
		keyAlgorithm      string
		keySize           int
	)
	command := &cobra.Command{
		Short: "Reconfigures an agent's properties",
		Use:   "reconfigure <agent-name>",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				_ = cmd.Help()
				cmdutil.Fatal("Not enough arguments given")
			}
			agentName := args[0]
			ctx := cmd.Context()
			clt, err := kube.NewKubernetesClientFromConfig(ctx, principalCfg.Namespace, "", principalCfg.KubeContext)
			if err != nil {
				cmdutil.Fatal("Could not create Kubernetes client: %v", err)
			}
			secret, err := agentcluster.GetClusterSecret(ctx, clt.Clientset, principalCfg.Namespace, agentName)
			if err != nil {
				cmdutil.Fatal("Unable to load agent configuration: %v", err)
			} else if secret == nil {
				cmd.PrintErrf("No configuration found for agent %s\n", agentName)
				os.Exit(1)
			}
			cluster, err := db.SecretToCluster(secret)
			if err != nil {
				cmdutil.Fatal("Unable to load agent configuration: invalid cluster secret: %v", err)
			}
			if reissueToken && cluster.Config.BearerToken == "" {
				cmdutil.Fatal("Agent %s has no resource proxy bearer token to reissue", agentName)
			}

			rejectUnusedKeyGenFlags(cmd, reissueClientCert, "are only used with --reissue-client-cert")

			if cmd.Flags().Changed("jwt-key") && !reissueToken {
				return fmt.Errorf("--jwt-key requires --reissue-token")
			}
			if cluster.Config.BearerToken != "" && (cmd.Flags().Changed("resource-proxy-username") || cmd.Flags().Changed("resource-proxy-password")) {
				return fmt.Errorf("--resource-proxy-username and --resource-proxy-password are incompatible with bearer-token authentication")
			}
			if rpServerAddr != "" && cluster.Config.BearerToken != "" {
				u, err := url.Parse(rpServerAddr)
				if err != nil || u.Scheme != "https" || u.Hostname() == "" {
					return fmt.Errorf("--resource-proxy-server must be an HTTPS URL with a host when the agent uses a bearer token")
				}
			}
			serverChanged := rpServerAddr != "" && rpServerAddr != cluster.Server
			configUpdates := make(map[string]any)
			var tlsUpdates map[string]any
			if serverChanged {
				cmd.Println("Setting new server address")
			}
			if rpUsername != "" && rpUsername != cluster.Config.Username {
				cmd.Println("Setting new username")
				configUpdates["username"] = rpUsername
			}
			if rpPassword != "" && rpPassword != cluster.Config.Password {
				cmd.Println("Setting new password")
				configUpdates["password"] = rpPassword
			}
			if reissueClientCert {
				keyOpts := parseKeyGenFlags(keyAlgorithm, keySize)
				clientCert, clientKey, caData, err := generateAgentClientCert(agentName, clt, days, keyOpts)
				if err != nil {
					cmdutil.Fatal("%v", err)
				}
				tlsUpdates = map[string]any{
					"caData":   []byte(caData),
					"certData": []byte(clientCert),
					"keyData":  []byte(clientKey),
				}
			}
			if reissueToken {
				token, err := issueAgentResourceProxyToken(ctx, clt, agentName, jwtKeyPath)
				if err != nil {
					return err
				}
				configUpdates["bearerToken"] = token
			}
			configChanged := len(configUpdates) != 0 || len(tlsUpdates) != 0
			if serverChanged || configChanged {
				if secret.Data == nil {
					secret.Data = make(map[string][]byte)
				}
				if serverChanged {
					secret.Data["server"] = []byte(strings.TrimRight(rpServerAddr, "/"))
				}
				if configChanged {
					data, err := mergeClusterConfig(secret.Data["config"], configUpdates, tlsUpdates)
					if err != nil {
						cmdutil.Fatal("Could not update cluster config: %v", err)
					}
					secret.Data["config"] = data
				}
				_, err := clt.Clientset.CoreV1().Secrets(principalCfg.Namespace).Update(ctx, secret, metav1.UpdateOptions{})
				if err != nil {
					cmdutil.Fatal("Unable to save cluster secret: %v", err)
				}
				cmd.Println("Cluster configuration saved")
			}
			return nil
		},
	}

	command.Flags().StringVar(&rpServerAddr, "resource-proxy-server", "", "Address of principal's resource-proxy (HTTPS URL required for bearer-token agents)")
	command.Flags().StringVar(&rpUsername, "resource-proxy-username", "", "The username for the resource-proxy")
	command.Flags().StringVar(&rpPassword, "resource-proxy-password", "", "The password for the resource-proxy")
	command.Flags().BoolVar(&reissueClientCert, "reissue-client-cert", false, "Reissue the agent's client cert")
	command.Flags().BoolVar(&reissueToken, "reissue-token", false, "Reissue the agent's resource proxy bearer token")
	command.Flags().StringVar(&jwtKeyPath, "jwt-key", "", "Path to the principal's PEM-encoded PKCS#8 RSA signing key for --reissue-token (defaults to the "+config.SecretNameJWT+" Secret)")
	command.Flags().IntVar(&days, "days", tlsutil.DefaultLeafCertValidityDays, "Number of days the client certificate is valid for (only used with --reissue-client-cert)")
	addKeyGenFlags(command, &keyAlgorithm, &keySize, "only used with --reissue-client-cert")
	return command
}

func clusterSecretName(agentName string) string {
	return "cluster-" + agentName
}

func checkClusterNameConflict(ctx context.Context, clientset kubernetes.Interface, namespace, agentName string) error {
	secrets, err := clientset.CoreV1().Secrets(namespace).List(
		ctx, metav1.ListOptions{
			LabelSelector: common.LabelKeySecretType + "=" + common.LabelValueSecretTypeCluster,
		},
	)
	if err != nil {
		return fmt.Errorf("could not list cluster secrets: %w", err)
	}
	ownSecret := clusterSecretName(agentName)
	for _, s := range secrets.Items {
		if s.Name == ownSecret {
			continue
		}
		// The cluster name and server are stored as plain fields in the secret
		// data, exactly as Argo CD reads them.
		if string(s.Data["name"]) == agentName {
			return fmt.Errorf(
				"cluster name %q is already used by cluster secret %q (server: %s); "+
					"Argo CD requires cluster names to be unique to resolve destination.name, "+
					"please choose a different name for the agent",
				agentName, s.Name, string(s.Data["server"]),
			)
		}
	}
	return nil
}

func serverURL(address, agentName string) (string, error) {
	_, err := netip.ParseAddrPort(address)
	if err != nil {
		// We now have a host:port address, so we need to validate the host
		tok := strings.SplitN(address, ":", 2)
		if len(tok) != 2 {
			return "", fmt.Errorf("invalid address: %s", address)
		}
		addr := tok[0]
		port := tok[1]
		if len(validation.NameIsDNSSubdomain(addr, false)) > 0 {
			return "", fmt.Errorf("invalid address: %s", address)
		}
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return "", fmt.Errorf("invalid port: %s", port)
		}
	}
	if !session.IsValidClientID(agentName) {
		return "", fmt.Errorf("invalid agent name")
	}
	return fmt.Sprintf("https://%s?agentName=%s", address, agentName), nil
}

func labelSliceToMap(labels []string) (map[string]string, error) {
	m := make(map[string]string)
	for _, ll := range labels {
		l := strings.SplitN(ll, "=", 2)
		if len(l) != 2 {
			return nil, fmt.Errorf("couldn't parse label definition '%s'", ll)
		}
		if v, ok := m[l[0]]; ok {
			return nil, fmt.Errorf("label '%s' already set with value '%s'", l[0], v)
		}
		m[l[0]] = l[1]
	}
	return m, nil
}

func loadClusterSecret(agentName string) (*v1alpha1.Cluster, error) {
	ctx := context.TODO()
	clt, err := kube.NewKubernetesClientFromConfig(ctx, principalCfg.Namespace, "", principalCfg.KubeContext)
	if err != nil {
		return nil, err
	}
	sec, err := clt.Clientset.CoreV1().Secrets(principalCfg.Namespace).Get(ctx, clusterSecretName(agentName), metav1.GetOptions{})
	if err != nil {
		if errors.IsNotFound(err) {
			return nil, nil
		} else {
			return nil, err
		}
	}
	clus, err := db.SecretToCluster(sec)
	if err != nil {
		return nil, fmt.Errorf("invalid cluster secret: %w", err)
	}
	return clus, nil
}
