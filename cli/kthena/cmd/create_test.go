/*
Copyright The Volcano Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientsetscheme "github.com/volcano-sh/kthena/client-go/clientset/versioned/scheme"
	networkingv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/networking/v1alpha1"
	workloadv1alpha1 "github.com/volcano-sh/kthena/pkg/apis/workload/v1alpha1"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	restfake "k8s.io/client-go/rest/fake"
	"sigs.k8s.io/yaml"
)

func TestApplyKthenaResource(t *testing.T) {
	tests := []struct {
		name       string
		apiVersion string
		kind       string
		resource   string
	}{
		{
			name:       "ModelServing",
			apiVersion: workloadv1alpha1.SchemeGroupVersion.String(),
			kind:       "ModelServing",
			resource:   "modelservings",
		},
		{
			name:       "ModelBooster",
			apiVersion: workloadv1alpha1.SchemeGroupVersion.String(),
			kind:       "ModelBooster",
			resource:   "modelboosters",
		},
		{
			name:       "AutoscalingPolicy",
			apiVersion: workloadv1alpha1.SchemeGroupVersion.String(),
			kind:       "AutoscalingPolicy",
			resource:   "autoscalingpolicies",
		},
		{
			name:       "ModelRoute",
			apiVersion: networkingv1alpha1.SchemeGroupVersion.String(),
			kind:       "ModelRoute",
			resource:   "modelroutes",
		},
		{
			name:       "ModelServer",
			apiVersion: networkingv1alpha1.SchemeGroupVersion.String(),
			kind:       "ModelServer",
			resource:   "modelservers",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
			obj := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": tt.apiVersion,
				"kind":       tt.kind,
				"metadata": map[string]interface{}{
					"name":      "test-resource",
					"namespace": "test-namespace",
				},
				"spec": map[string]interface{}{},
			}}

			if err := applyKthenaResource(context.Background(), client, obj); err != nil {
				t.Fatalf("applyKthenaResource() error = %v", err)
			}

			actions := client.Actions()
			if len(actions) != 1 {
				t.Fatalf("expected 1 client action, got %d", len(actions))
			}
			action := actions[0]
			if action.GetVerb() != "create" {
				t.Errorf("expected create action, got %q", action.GetVerb())
			}
			assert.Equal(t, obj.GroupVersionKind().GroupVersion().WithResource(tt.resource), action.GetResource())
			if action.GetNamespace() != "test-namespace" {
				t.Errorf("expected namespace %q, got %q", "test-namespace", action.GetNamespace())
			}
		})
	}
}

func TestApplyKthenaResourceRejectsUnsupportedKind(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(networkingv1alpha1.SchemeGroupVersion.WithKind("Unsupported"))
	obj.SetName("test-resource")
	obj.SetNamespace(metav1.NamespaceDefault)

	err := applyKthenaResource(context.Background(), client, obj)
	if err == nil || err.Error() != "unsupported resource type: Unsupported" {
		t.Fatalf("expected unsupported resource error, got %v", err)
	}
}

func TestApplyKthenaResourcePreservesCRDDefaults(t *testing.T) {
	tests := []struct {
		name                string
		apiVersion          string
		kind                string
		spec                string
		wantFields          map[string]string // An empty expectation means the field must be omitted.
		wantDefaultedFields map[string]string
		invalidFields       []string
	}{
		{
			name:       "ModelServer with endpoint port",
			apiVersion: networkingv1alpha1.SchemeGroupVersion.String(),
			kind:       "ModelServer",
			spec:       `{"inferenceEngine":"vLLM","endpoints":[{"name":"backend","address":"127.0.0.1","port":8000}]}`,
			wantFields: map[string]string{"workloadPort": ""},
		},
		{
			name:       "ModelServer with workload port",
			apiVersion: networkingv1alpha1.SchemeGroupVersion.String(),
			kind:       "ModelServer",
			spec:       `{"inferenceEngine":"vLLM","workloadSelector":{"matchLabels":{"app":"demo"}},"workloadPort":{"port":8000,"protocol":"https"}}`,
			wantFields: map[string]string{"workloadPort": `{"port":8000,"protocol":"https"}`},
		},
		{
			name:          "ModelServer with explicit zero workload port",
			apiVersion:    networkingv1alpha1.SchemeGroupVersion.String(),
			kind:          "ModelServer",
			spec:          `{"inferenceEngine":"vLLM","endpoints":[{"name":"backend","address":"127.0.0.1","port":8000}],"workloadPort":{"port":0}}`,
			wantFields:    map[string]string{"workloadPort": `{"port":0}`},
			invalidFields: []string{"spec.workloadPort.port"},
		},
		{
			name:          "ModelServer with explicit empty workload port",
			apiVersion:    networkingv1alpha1.SchemeGroupVersion.String(),
			kind:          "ModelServer",
			spec:          `{"inferenceEngine":"vLLM","endpoints":[{"name":"backend","address":"127.0.0.1","port":8000}],"workloadPort":{}}`,
			wantFields:    map[string]string{"workloadPort": `{}`},
			invalidFields: []string{"spec.workloadPort.port"},
		},
		{
			name:                "ModelRoute without a rate limit unit",
			apiVersion:          networkingv1alpha1.SchemeGroupVersion.String(),
			kind:                "ModelRoute",
			spec:                `{"modelName":"demo","rules":[{"targetModels":[{"modelServerName":"demo"}]}],"rateLimit":{"inputTokensPerUnit":100}}`,
			wantFields:          map[string]string{"rateLimit": `{"inputTokensPerUnit":100}`},
			wantDefaultedFields: map[string]string{"rateLimit": `{"inputTokensPerUnit":100,"unit":"second"}`},
		},
		{
			name:          "ModelRoute with explicit empty rate limit unit",
			apiVersion:    networkingv1alpha1.SchemeGroupVersion.String(),
			kind:          "ModelRoute",
			spec:          `{"modelName":"demo","rules":[{"targetModels":[{"modelServerName":"demo"}]}],"rateLimit":{"inputTokensPerUnit":100,"unit":""}}`,
			wantFields:    map[string]string{"rateLimit": `{"inputTokensPerUnit":100,"unit":""}`},
			invalidFields: []string{"spec.rateLimit.unit"},
		},
		{
			name:       "ModelServing without plugin and rollout defaults",
			apiVersion: workloadv1alpha1.SchemeGroupVersion.String(),
			kind:       "ModelServing",
			spec: `{
				"plugins":[{"name":"demo-pod-tweaks"}],
				"rolloutStrategy":{"updateMethod":"InPlace","evictionStrategy":{"minAvailable":1}},
				"template":{"roles":[{"name":"entry","workerReplicas":0,"entryTemplate":{"spec":{"containers":[{"name":"app","image":"nginx"}]}}}]}
			}`,
			wantFields: map[string]string{
				"plugins":         `[{"name":"demo-pod-tweaks"}]`,
				"rolloutStrategy": `{"updateMethod":"InPlace","evictionStrategy":{"minAvailable":1}}`,
			},
			wantDefaultedFields: map[string]string{
				"plugins":         `[{"name":"demo-pod-tweaks","type":"BuiltIn"}]`,
				"rolloutStrategy": `{"type":"ServingGroupRollingUpdate","updateMethod":"InPlace","evictionStrategy":{"protectionLevel":"ServingGroup","minAvailable":1}}`,
			},
		},
		{
			name:       "ModelServing with explicit empty plugin and rollout settings",
			apiVersion: workloadv1alpha1.SchemeGroupVersion.String(),
			kind:       "ModelServing",
			spec: `{
				"plugins":[{"name":"demo-pod-tweaks","type":""}],
				"rolloutStrategy":{"type":"","updateMethod":"InPlace","evictionStrategy":{"protectionLevel":"","minAvailable":1}},
				"template":{"roles":[{"name":"entry","workerReplicas":0,"entryTemplate":{"spec":{"containers":[{"name":"app","image":"nginx"}]}}}]}
			}`,
			wantFields: map[string]string{
				"plugins":         `[{"name":"demo-pod-tweaks","type":""}]`,
				"rolloutStrategy": `{"type":"","updateMethod":"InPlace","evictionStrategy":{"protectionLevel":"","minAvailable":1}}`,
			},
			invalidFields: []string{"spec.plugins[0].type", "spec.rolloutStrategy.type", "spec.rolloutStrategy.evictionStrategy.protectionLevel"},
		},
		{
			name:                "AutoscalingPolicy without tolerance",
			apiVersion:          workloadv1alpha1.SchemeGroupVersion.String(),
			kind:                "AutoscalingPolicy",
			spec:                `{"homogeneousTarget":{"target":{"targetRef":{"name":"demo"}},"minReplicas":1,"maxReplicas":3}}`,
			wantFields:          map[string]string{"tolerancePercent": ""},
			wantDefaultedFields: map[string]string{"tolerancePercent": "10"},
		},
		{
			name:                "AutoscalingPolicy with explicit zero tolerance",
			apiVersion:          workloadv1alpha1.SchemeGroupVersion.String(),
			kind:                "AutoscalingPolicy",
			spec:                `{"tolerancePercent":0,"homogeneousTarget":{"target":{"targetRef":{"name":"demo"}},"minReplicas":1,"maxReplicas":3}}`,
			wantFields:          map[string]string{"tolerancePercent": "0"},
			wantDefaultedFields: map[string]string{"tolerancePercent": "0"},
		},
		{
			name:          "AutoscalingPolicy with negative tolerance",
			apiVersion:    workloadv1alpha1.SchemeGroupVersion.String(),
			kind:          "AutoscalingPolicy",
			spec:          `{"tolerancePercent":-1,"homogeneousTarget":{"target":{"targetRef":{"name":"demo"}},"minReplicas":1,"maxReplicas":3}}`,
			wantFields:    map[string]string{"tolerancePercent": "-1"},
			invalidFields: []string{"spec.tolerancePercent"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var spec map[string]interface{}
			require.NoError(t, json.Unmarshal([]byte(tc.spec), &spec))
			obj := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": tc.apiVersion,
				"kind":       tc.kind,
				"metadata":   map[string]interface{}{"name": "test", "namespace": "default"},
				"spec":       spec,
			}}
			if len(tc.invalidFields) == 0 {
				// Keep checking serialization by callers that construct typed API objects.
				typed, err := clientsetscheme.Scheme.New(obj.GroupVersionKind())
				require.NoError(t, err)
				require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, typed))
				typedBody, err := json.Marshal(typed)
				require.NoError(t, err)
				assertCreateSpecFields(t, typedBody, tc.wantFields)
			}
			var requestBody, responseBody []byte
			httpClient := restfake.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
				assert.Equal(t, http.MethodPost, req.Method)
				var err error
				requestBody, err = io.ReadAll(req.Body)
				require.NoError(t, err)
				var request unstructured.Unstructured
				require.NoError(t, request.UnmarshalJSON(requestBody))

				// Apply the same structural defaulting and OpenAPI validation as the API server.
				structural, validator := loadCreateCRDSchema(t, obj.GroupVersionKind(), filepath.Base(req.URL.Path))
				defaulting.Default(request.Object, structural)
				errs := validation.ValidateCustomResource(nil, request.Object, validator)
				code := http.StatusCreated
				var response interface{} = &request
				if len(errs) > 0 {
					apiErr := apierrors.NewInvalid(request.GroupVersionKind().GroupKind(), request.GetName(), errs)
					apiErr.ErrStatus.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}
					code = int(apiErr.ErrStatus.Code)
					response = apiErr.ErrStatus
				}
				responseBody, err = json.Marshal(response)
				require.NoError(t, err)
				return &http.Response{
					StatusCode: code,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(responseBody)),
				}, nil
			})
			client, err := dynamic.NewForConfigAndClient(&rest.Config{Host: "https://example.invalid"}, httpClient)
			require.NoError(t, err)
			err = applyKthenaResource(t.Context(), client, obj)
			assertCreateSpecFields(t, requestBody, tc.wantFields)
			if len(tc.invalidFields) > 0 {
				require.True(t, apierrors.IsInvalid(err), "expected CRD validation error, got %v", err)
				for _, field := range tc.invalidFields {
					assert.ErrorContains(t, err, field)
				}
				return
			}
			require.NoError(t, err)
			assertCreateSpecFields(t, responseBody, tc.wantDefaultedFields)
		})
	}
}

func assertCreateSpecFields(t *testing.T, body []byte, wantFields map[string]string) {
	t.Helper()
	var obj struct {
		Spec map[string]json.RawMessage `json:"spec"`
	}
	require.NoError(t, json.Unmarshal(body, &obj))
	for key, want := range wantFields {
		if want == "" {
			assert.NotContains(t, obj.Spec, key)
			continue
		}
		assert.JSONEq(t, want, string(obj.Spec[key]), key)
	}
}

func loadCreateCRDSchema(t *testing.T, gvk schema.GroupVersionKind, resource string) (*structuralschema.Structural, validation.SchemaValidator) {
	t.Helper()
	chart, _, _ := strings.Cut(gvk.Group, ".")
	path := filepath.Join("..", "..", "..", "charts", "kthena", "charts", chart, "crds", gvk.Group+"_"+resource+".yaml")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var crd apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(data, &crd))
	require.Equal(t, gvk.Kind, crd.Spec.Names.Kind)
	for _, version := range crd.Spec.Versions {
		if version.Name == gvk.Version {
			var props apiextensions.JSONSchemaProps
			require.NoError(t, apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(version.Schema.OpenAPIV3Schema, &props, nil))
			structural, err := structuralschema.NewStructural(&props)
			require.NoError(t, err)
			validator, _, err := validation.NewSchemaValidator(&props)
			require.NoError(t, err)
			return structural, validator
		}
	}
	t.Fatalf("CRD %s has no version %s", crd.Name, gvk.Version)
	return nil, nil
}

func TestLoadTemplateValuesNamespace(t *testing.T) {
	tests := []struct {
		name         string
		valuesFile   string
		set          map[string]string
		namespace    string
		namespaceSet bool
		want         string
	}{
		{name: "flag default", namespace: "default", want: "default"},
		{name: "explicit flag", namespace: "prod", namespaceSet: true, want: "prod"},
		{name: "values file without flag", valuesFile: "namespace: from-file\n", namespace: "default", want: "from-file"},
		{name: "explicit flag overrides values file", valuesFile: "namespace: from-file\n", namespace: "prod", namespaceSet: true, want: "prod"},
		{name: "--set without flag", set: map[string]string{"namespace": "from-set"}, namespace: "default", want: "from-set"},
		{name: "explicit flag overrides --set", set: map[string]string{"namespace": "from-set"}, namespace: "prod", namespaceSet: true, want: "prod"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldValuesFile, oldNamespace, oldName, oldFlags := valuesFile, namespace, name, manifestFlags
			t.Cleanup(func() {
				valuesFile, namespace, name, manifestFlags = oldValuesFile, oldNamespace, oldName, oldFlags
			})

			valuesFile, name, namespace, manifestFlags = "", "", tt.namespace, tt.set
			if tt.valuesFile != "" {
				valuesFile = filepath.Join(t.TempDir(), "values.yaml")
				if err := os.WriteFile(valuesFile, []byte(tt.valuesFile), 0o600); err != nil {
					t.Fatalf("failed to write values file: %v", err)
				}
			}

			values, err := loadTemplateValues(tt.namespaceSet)
			if err != nil {
				t.Fatalf("loadTemplateValues() error = %v", err)
			}
			if got := values["namespace"]; got != tt.want {
				t.Errorf("namespace = %v, want %q", got, tt.want)
			}
		})
	}
}

func TestAskForConfirmation(t *testing.T) {
	tests := []struct {
		name  string
		input io.Reader
		want  bool
	}{
		{name: "line", input: strings.NewReader("Y\n"), want: true},
		{name: "yes at EOF", input: strings.NewReader("yes"), want: true},
		{name: "no at EOF", input: strings.NewReader("no")},
		{name: "empty input", input: strings.NewReader("")},
		{name: "read failure", input: io.MultiReader(strings.NewReader("yes"), iotest.ErrReader(io.ErrUnexpectedEOF))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := askForConfirmation(tt.input, io.Discard, "Apply?"); got != tt.want {
				t.Fatalf("askForConfirmation() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestDecodeManifest(t *testing.T) {
	first := "kind: ModelServing\nmetadata:\n  name: first\n"
	second := "kind: ModelServer\nmetadata:\n  name: second\n"
	t.Run("documents stay in order and empty documents are skipped", func(t *testing.T) {
		resources, err := decodeManifest(first + "---\n# empty\n---\n" + second)
		if err != nil {
			t.Fatal(err)
		}
		if len(resources) != 2 || resources[0].GetName() != "first" || resources[1].GetName() != "second" {
			t.Fatalf("expected both resources in document order, got %v", resources)
		}
	})
	t.Run("malformed later document returns no resources", func(t *testing.T) {
		resources, err := decodeManifest(first + "---\nmetadata: [\n")
		if err == nil || !strings.Contains(err.Error(), "document 2") {
			t.Fatalf("expected error for document 2, got %v", err)
		}
		if len(resources) != 0 {
			t.Fatalf("received %d resources from an invalid manifest", len(resources))
		}
	})
}

func TestCreateManifestRejectsPositionalArguments(t *testing.T) {
	cmd, args, err := GetRootCmd().Find([]string{"create", "manifest", "my-model"})
	if err != nil {
		t.Fatalf("Find() error = %v", err)
	}
	if err := cmd.ValidateArgs(args); err == nil || !strings.Contains(err.Error(), "my-model") {
		t.Fatalf("ValidateArgs(%q) = %v, want an error naming my-model", args, err)
	}
	if err := cmd.ValidateArgs(nil); err != nil {
		t.Fatalf("ValidateArgs(nil) error = %v", err)
	}
}

func TestDecodeTemplateValues(t *testing.T) {
	tests := []struct {
		name, input, wantNamespace, wantErr string
	}{
		{name: "empty"},
		{name: "single mapping", input: "namespace: staging", wantNamespace: "staging"},
		{name: "inline document", input: "--- {namespace: staging}", wantNamespace: "staging"},
		{name: "document marker after header", input: "# values\n---\nnamespace: staging\n", wantNamespace: "staging"},
		{name: "empty trailing document", input: "namespace: staging\n---\n# end\n", wantNamespace: "staging"},
		{name: "extra mapping", input: "name: demo\n---\nnamespace: staging\n", wantErr: "values file must contain a single YAML mapping"},
		{name: "malformed extra document", input: "name: demo\n---\nnamespace: [\n", wantErr: "document 2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values := make(map[string]interface{})
			err := decodeTemplateValues([]byte(tt.input), &values)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := values["namespace"].(string); got != tt.wantNamespace {
				t.Errorf("namespace = %q, want %q", got, tt.wantNamespace)
			}
		})
	}
}
