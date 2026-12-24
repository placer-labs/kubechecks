package generator

import (
	"errors"
	"slices"
	"testing"

	argov1alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestGetGenerators(t *testing.T) {
	generators := getGenerators(fake.NewClientBuilder().Build(), "argocd", nil)

	assert.Len(t, generators, len(generatorNames))
	supported := []string{"List", "Clusters", "Git", "Matrix", "Merge"}
	for _, name := range generatorNames {
		_, isStub := generators[name].(unsupportedGenerator)
		if slices.Contains(supported, name) {
			assert.NotNil(t, generators[name], "expected generator %q to be registered", name)
			assert.False(t, isStub, "expected generator %q to not be a stub", name)
		} else {
			assert.True(t, isStub, "expected generator %q to be a stub", name)
		}
	}
}

func TestGenerateApplications_UnsupportedGenerators(t *testing.T) {
	fakeClient := fake.NewClientBuilder().Build()

	for name, gen := range map[string]argov1alpha1.ApplicationSetGenerator{
		"SCMProvider": {SCMProvider: &argov1alpha1.SCMProviderGenerator{}},
		"PullRequest": {PullRequest: &argov1alpha1.PullRequestGenerator{}},
		"Merge(List, Plugin)": {Merge: &argov1alpha1.MergeGenerator{
			MergeKeys: []string{"name"},
			Generators: []argov1alpha1.ApplicationSetNestedGenerator{
				{List: &argov1alpha1.ListGenerator{Elements: []apiextensionsv1.JSON{{Raw: []byte(`{"name": "app1"}`)}}}},
				{Plugin: &argov1alpha1.PluginGenerator{}},
			},
		}},
	} {
		t.Run(name+" generator is reported as unsupported", func(t *testing.T) {
			appset := argov1alpha1.ApplicationSet{
				Name: "unsupported",
				Spec: argov1alpha1.ApplicationSetSpec{
					GoTemplate: true,
					Generators: []argov1alpha1.ApplicationSetGenerator{gen},
					Template: argov1alpha1.ApplicationSetTemplate{
						ApplicationSetTemplateMeta: argov1alpha1.ApplicationSetTemplateMeta{Name: "{{ .name }}"},
						Spec: argov1alpha1.ApplicationSpec{
							Project:     "default",
							Source:      &argov1alpha1.ApplicationSource{RepoURL: "https://example.com/repo.git", Path: "."},
							Destination: argov1alpha1.ApplicationDestination{Server: "https://kubernetes.default.svc"},
						},
					},
				},
			}

			var err error
			require.NotPanics(t, func() {
				_, _, err = generateApplications(appset, getGenerators(fakeClient, "argocd", nil), fakeClient)
			})
			var unsupported UnsupportedGeneratorError
			assert.ErrorAs(t, err, &unsupported)
		})
	}
}

// An unsupported generator listed first must not hide a real error from a
// generator after it: the real error is what gets reported.
func TestGenerateApplications_RealErrorWinsOverUnsupported(t *testing.T) {
	fakeClient := fake.NewClientBuilder().Build()
	appset := argov1alpha1.ApplicationSet{
		Spec: argov1alpha1.ApplicationSetSpec{
			GoTemplate: true,
			Generators: []argov1alpha1.ApplicationSetGenerator{
				{Plugin: &argov1alpha1.PluginGenerator{}},
				{List: &argov1alpha1.ListGenerator{Elements: []apiextensionsv1.JSON{{Raw: []byte(`{"name": "app1"}`)}}}},
			},
			Template: argov1alpha1.ApplicationSetTemplate{
				ApplicationSetTemplateMeta: argov1alpha1.ApplicationSetTemplateMeta{Name: "{{ noSuchFunction .name }}"},
				Spec: argov1alpha1.ApplicationSpec{
					Project:     "default",
					Source:      &argov1alpha1.ApplicationSource{RepoURL: "https://example.com/repo.git", Path: "."},
					Destination: argov1alpha1.ApplicationDestination{Server: "https://kubernetes.default.svc"},
				},
			},
		},
	}

	_, reason, err := generateApplications(appset, getGenerators(fakeClient, "argocd", nil), fakeClient)
	require.Error(t, err)
	_, unsupported := errors.AsType[UnsupportedGeneratorError](err)
	assert.False(t, unsupported, "got %v", err)
	assert.EqualValues(t, argov1alpha1.ApplicationSetReasonRenderTemplateParamsError, reason)
}
