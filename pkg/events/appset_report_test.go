package events

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	affectedappsmocks "github.com/zapier/kubechecks/mocks/affected_apps/mocks"
	generatorsmocks "github.com/zapier/kubechecks/mocks/generator/mocks"
	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/affected_apps"
	"github.com/zapier/kubechecks/pkg/generator"
	"github.com/zapier/kubechecks/pkg/git"
)

func appSetNamed(name string) v1alpha1.ApplicationSet {
	return v1alpha1.ApplicationSet{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func TestGenerateListOfAffectedApps_RecoversGeneratorPanic(t *testing.T) {
	gen := new(generatorsmocks.MockAppsGenerator)
	gen.On("GenerateApplicationSetApps", mock.Anything, mock.MatchedBy(func(a v1alpha1.ApplicationSet) bool { return a.Name == "broken" }), mock.Anything, mock.Anything).
		Run(func(mock.Arguments) { panic("nil pointer dereference") })
	gen.On("GenerateApplicationSetApps", mock.Anything, mock.MatchedBy(func(a v1alpha1.ApplicationSet) bool { return a.Name == "working" }), mock.Anything, mock.Anything).
		Return([]v1alpha1.Application{{ObjectMeta: metav1.ObjectMeta{Name: "app1"}, Spec: v1alpha1.ApplicationSpec{Source: &v1alpha1.ApplicationSource{Path: "app1"}}}}, nil)

	matcher := new(affectedappsmocks.MockMatcher)
	matcher.On("AffectedApps", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(affected_apps.AffectedItems{
		ApplicationSets: []v1alpha1.ApplicationSet{appSetNamed("broken"), appSetNamed("working")},
	}, nil)

	ce := &CheckEvent{generator: gen, matcher: matcher, logger: zerolog.Nop(), fileList: []string{"app1/values.yaml"}}

	require.NotPanics(t, func() {
		err := ce.GenerateListOfAffectedApps(context.Background(), &git.Repo{}, "main", MockInitMatcherFn())
		require.NoError(t, err)
	})

	var broken []appSetSpecFinding
	for _, f := range ce.appSetSpecFindings {
		require.NotEqual(t, "working (ApplicationSet)", f.AppName)
		if f.AppName == "broken (ApplicationSet)" {
			broken = append(broken, f)
		}
	}
	require.Len(t, ce.affectedItems.Applications, 1, "a panicking appset must not stop the others")
	assert.Equal(t, "app1", ce.affectedItems.Applications[0].Name)
	require.Len(t, broken, 1)
	assert.Equal(t, pkg.StatePanic, broken[0].State)
	assert.Contains(t, broken[0].Body, "nil pointer dereference")
}

func TestAppSetErrorFinding(t *testing.T) {
	t.Run("a generation error fails the check", func(t *testing.T) {
		f := appSetErrorFinding(appSetNamed("orbit"), errors.New("error parsing label selector"))

		assert.Equal(t, "orbit (ApplicationSet)", f.AppName)
		assert.Equal(t, pkg.StateError, f.State)
		assert.Contains(t, f.Body, "error parsing label selector")
	})

	t.Run("an unsupported generator is only a warning", func(t *testing.T) {
		err := fmt.Errorf("error generating applications: %w", generator.UnsupportedGeneratorError{Generator: "Plugin"})
		f := appSetErrorFinding(appSetNamed("orbit"), err)

		assert.Equal(t, pkg.StateWarning, f.State)
		assert.Contains(t, f.Action, "Plugin")
	})

	t.Run("sections are qualified with the namespace", func(t *testing.T) {
		a, b := appSetNamed("orbit"), appSetNamed("orbit")
		a.Namespace, b.Namespace = "team-a", "team-b"

		assert.Equal(t, "team-a/orbit (ApplicationSet)", appSetErrorFinding(a, errors.New("boom")).AppName)
		assert.Equal(t, "team-b/orbit (ApplicationSet)", appSetErrorFinding(b, errors.New("boom")).AppName)
	})
}
