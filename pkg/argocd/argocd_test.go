package argocd

import (
	"context"
	"fmt"
	"testing"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient/application"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlFake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/argoproj-labs/argocd-image-updater/api/v1alpha1"
	"github.com/argoproj-labs/argocd-image-updater/pkg/common"
	"github.com/argoproj-labs/argocd-image-updater/pkg/kube"
	"github.com/argoproj-labs/argocd-image-updater/registry-scanner/pkg/image"
	registryKube "github.com/argoproj-labs/argocd-image-updater/registry-scanner/pkg/kube"
	"github.com/argoproj-labs/argocd-image-updater/test/fake"
)

func Test_GetImagesFromApplication(t *testing.T) {
	t.Run("Get list of images from application", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"nginx:1.12.2", "that/image", "quay.io/dexidp/dex:v1.23.0"},
				},
			},
		}
		applicationImages := &ApplicationImages{
			Application: *application,
			Images:      ImageList{},
		}
		imageList := GetImagesFromApplication(applicationImages)
		require.Len(t, imageList, 3)
		assert.Equal(t, "nginx", imageList[0].ImageName)
		assert.Equal(t, "that/image", imageList[1].ImageName)
		assert.Equal(t, "dexidp/dex", imageList[2].ImageName)
	})

	t.Run("Get list of images from application that has no images", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				Summary: v1alpha1.ApplicationSummary{},
			},
		}
		applicationImages := &ApplicationImages{
			Application: *application,
			Images:      ImageList{},
		}
		imageList := GetImagesFromApplication(applicationImages)
		assert.Empty(t, imageList)
	})

	t.Run("Get list of images from application that has force-update", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				Summary: v1alpha1.ApplicationSummary{},
			},
		}
		imgToUpdate := image.NewFromIdentifier("nginx")
		image := NewImage(imgToUpdate)
		image.ForceUpdate = true

		applicationImages := &ApplicationImages{
			Application: *application,
			Images:      ImageList{image},
		}

		imageList := GetImagesFromApplication(applicationImages)
		require.Len(t, imageList, 1)
		assert.Equal(t, "nginx", imageList[0].ImageName)
		assert.Nil(t, imageList[0].ImageTag)
	})

	t.Run("Force-update with digest strategy preserves constraint (issue #1344)", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				Summary: v1alpha1.ApplicationSummary{},
			},
		}
		// Create image with tag (which will be used as constraint for digest strategy)
		// This mimics the scenario: forceUpdate=true + updateStrategy=digest + tag as version constraint
		imgToUpdate := image.NewFromIdentifier("nginx:1.14")
		img := NewImage(imgToUpdate)
		img.ForceUpdate = true
		img.UpdateStrategy = image.StrategyDigest

		applicationImages := &ApplicationImages{
			Application: *application,
			Images:      ImageList{img},
		}

		// Get the live images list
		imageList := GetImagesFromApplication(applicationImages)
		require.Len(t, imageList, 1)
		assert.Equal(t, "nginx", imageList[0].ImageName)
		// The returned image should have nil tag (it's for matching with live images)
		assert.Nil(t, imageList[0].ImageTag)
		// Ensure a copy was created (no in-place mutation of the original).
		require.NotSame(t, img.ContainerImage, imageList[0])

		// CRITICAL: The original image's tag should be preserved for use as version constraint
		// This is the fix for issue #1344 - without the fix, img.ImageTag would be nil here
		require.NotNil(t, img.ImageTag, "Original image tag should be preserved for constraint")
		assert.Equal(t, "1.14", img.ImageTag.TagName, "Constraint tag should be available")

		// Verify the update strategy is still set correctly
		assert.Equal(t, image.StrategyDigest, img.UpdateStrategy, "Update strategy should remain digest")

		// Verify that the constraint would work with digest strategy validation
		// Digest strategy requires a non-empty constraint (vc.Constraint != "")
		assert.NotEmpty(t, img.ImageTag.TagName, "Constraint must be non-empty for digest strategy")
	})

	t.Run("Force-update avoids duplicates when image already in status", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				Summary: v1alpha1.ApplicationSummary{
					// Image already exists in the application status
					Images: []string{
						"nginx:1.14",
					},
				},
			},
		}
		// Create image with forceUpdate that has the same name/registry as the status image
		imgToUpdate := image.NewFromIdentifier("nginx:1.14")
		img := NewImage(imgToUpdate)
		img.ForceUpdate = true

		applicationImages := &ApplicationImages{
			Application: *application,
			Images:      ImageList{img},
		}

		// Get the live images list
		imageList := GetImagesFromApplication(applicationImages)

		// Should only have 1 image (from status), not 2 (duplicate prevented)
		require.Len(t, imageList, 1, "Should not create duplicate entry for image already in status")
		assert.Equal(t, "nginx", imageList[0].ImageName)
	})
}

func Test_GetImagesAndAliasesFromApplication(t *testing.T) {
	t.Run("Get list of images from application", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"nginx:1.12.2", "that/image", "quay.io/dexidp/dex:v1.23.0"},
				},
			},
		}
		applicationImages := &ApplicationImages{
			Application: *application,
			Images: ImageList{
				NewImage(image.NewFromIdentifier("nginx:1.12.2")),
				NewImage(image.NewFromIdentifier("that/image")),
				NewImage(image.NewFromIdentifier("quay.io/dexidp/dex:v1.23.0")),
			},
		}

		imageList := GetImagesAndAliasesFromApplication(applicationImages)

		require.Len(t, imageList, 3)
		assert.Equal(t, "nginx", imageList[0].ImageName)
		assert.Equal(t, "that/image", imageList[1].ImageName)
		assert.Equal(t, "dexidp/dex", imageList[2].ImageName)
	})

	t.Run("Get list of images and image aliases from application that has no images", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				Summary: v1alpha1.ApplicationSummary{},
			},
		}
		applicationImages := &ApplicationImages{
			Application: *application,
			Images:      ImageList{},
		}

		imageList := GetImagesAndAliasesFromApplication(applicationImages)
		assert.Empty(t, imageList)
	})

	t.Run("Non-live images are excluded from the result", func(t *testing.T) {
		// Only nginx is live; redis is configured but not running in the cluster.
		// GetImagesAndAliasesFromApplication must return only nginx.
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"nginx:1.25.0"},
				},
			},
		}
		applicationImages := &ApplicationImages{
			Application: *application,
			Images: ImageList{
				NewImage(image.NewFromIdentifier("nginx:1.25.0")),
				NewImage(image.NewFromIdentifier("redis:7.0")),
			},
		}

		imageList := GetImagesAndAliasesFromApplication(applicationImages)

		require.Len(t, imageList, 1)
		assert.Equal(t, "nginx", imageList[0].ImageName)
	})
}

func Test_GetApplicationType(t *testing.T) {
	t.Run("Get application of type Helm", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"nginx:1.12.2", "that/image", "quay.io/dexidp/dex:v1.23.0"},
				},
			},
		}
		appType := GetApplicationType(application, nil)
		assert.Equal(t, ApplicationTypeHelm, appType)
		assert.Equal(t, "Helm", appType.String())
	})

	t.Run("Get application of type Kustomize", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"nginx:1.12.2", "that/image", "quay.io/dexidp/dex:v1.23.0"},
				},
			},
		}
		appType := GetApplicationType(application, nil)
		assert.Equal(t, ApplicationTypeKustomize, appType)
		assert.Equal(t, "Kustomize", appType.String())
	})

	t.Run("Plugin app with nil wbc returns Plugin type", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"nginx:1.12.2", "that/image", "quay.io/dexidp/dex:v1.23.0"},
				},
			},
		}
		appType := GetApplicationType(application, nil)
		assert.Equal(t, ApplicationTypePlugin, appType)
		assert.Equal(t, "Plugin", appType.String())
	})

	t.Run("Get application with kustomize target", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"nginx:1.12.2", "that/image", "quay.io/dexidp/dex:v1.23.0"},
				},
			},
		}
		// Create a WriteBackConfig with kustomization target to test the logic
		wbc := &WriteBackConfig{
			KustomizeBase: ".",
		}
		appType := GetApplicationType(application, wbc)
		assert.Equal(t, ApplicationTypeKustomize, appType)
	})

	t.Run("Plugin app with git write-back returns Helm type", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Plugin: &v1alpha1.ApplicationSourcePlugin{},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
			},
		}
		wbc := &WriteBackConfig{
			Method: WriteBackGit,
		}
		appType := GetApplicationType(application, wbc)
		assert.Equal(t, ApplicationTypeHelm, appType)
	})

	t.Run("Plugin app with kustomization write-back target returns Kustomize type", func(t *testing.T) {
		// writeBackTarget: "kustomization" sets wbc.KustomizeBase via parseKustomizeBase().
		// getApplicationSourceType() checks KustomizeBase first, so the Plugin source type
		// is never reached — this is why Plugin + kustomization already works without the
		// new Plugin branch added in this patch.
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Plugin: &v1alpha1.ApplicationSourcePlugin{},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
			},
		}
		wbc := &WriteBackConfig{
			Method:        WriteBackGit,
			KustomizeBase: "k8s/apps/my-app", // set by parseKustomizeBase when writeBackTarget: "kustomization"
		}
		assert.Equal(t, ApplicationTypeKustomize, GetApplicationType(application, wbc))
	})

	t.Run("Plugin app with argocd write-back returns Plugin type", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
			},
		}
		// nil wbc → Plugin type
		assert.Equal(t, ApplicationTypePlugin, GetApplicationType(application, nil))
		// explicit argocd method → Plugin type
		wbc := &WriteBackConfig{Method: WriteBackApplication}
		assert.Equal(t, ApplicationTypePlugin, GetApplicationType(application, wbc))
	})

}

func Test_GetApplicationSourceType(t *testing.T) {
	t.Run("Get application Source Type for Helm", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"nginx:1.12.2", "that/image", "quay.io/dexidp/dex:v1.23.0"},
				},
			},
		}
		appType := GetApplicationSourceType(application, nil)
		assert.Equal(t, v1alpha1.ApplicationSourceTypeHelm, appType)
	})

	t.Run("Get application Source type for Kustomize", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"nginx:1.12.2", "that/image", "quay.io/dexidp/dex:v1.23.0"},
				},
			},
		}
		appType := GetApplicationSourceType(application, nil)
		assert.Equal(t, v1alpha1.ApplicationSourceTypeKustomize, appType)
	})

	t.Run("Get application of unknown Type", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"nginx:1.12.2", "that/image", "quay.io/dexidp/dex:v1.23.0"},
				},
			},
		}
		appType := GetApplicationType(application, nil)
		assert.NotEqual(t, v1alpha1.ApplicationSourceTypeHelm, appType)
		assert.NotEqual(t, v1alpha1.ApplicationSourceTypeKustomize, appType)
	})

	t.Run("Get application Source type with kustomize target", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"nginx:1.12.2", "that/image", "quay.io/dexidp/dex:v1.23.0"},
				},
			},
		}

		// Create a WriteBackConfig with kustomization target to test the logic
		wbc := &WriteBackConfig{
			KustomizeBase: ".",
		}

		appType := GetApplicationSourceType(application, wbc)
		assert.Equal(t, v1alpha1.ApplicationSourceTypeKustomize, appType)
	})
}

func Test_GetApplicationSource(t *testing.T) {
	t.Run("Get application Source for Helm from monosource application", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:  "image.tag",
								Value: "1.0.0",
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{},
		}

		appSource := GetApplicationSource(context.Background(), application, nil)
		assert.NotNil(t, appSource.Helm)
	})

	t.Run("Get application Source for Kustomize from monosource application", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Kustomize: &v1alpha1.ApplicationSourceKustomize{
						Images: v1alpha1.KustomizeImages{
							"jannfis/foobar:1.0.0",
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{},
		}

		appSource := GetApplicationSource(context.Background(), application, nil)
		assert.NotNil(t, appSource.Kustomize)
	})

	t.Run("Get application of unknown Type", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL: "https://example.argocd",
				},
			},
			Status: v1alpha1.ApplicationStatus{},
		}

		appSource := GetApplicationSource(context.Background(), application, nil)
		assert.NotEmpty(t, appSource)
	})

	t.Run("Get application Source for Helm from multisource application", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					v1alpha1.ApplicationSource{
						Path: "sources/source1",
						Helm: &v1alpha1.ApplicationSourceHelm{
							Parameters: []v1alpha1.HelmParameter{
								{
									Name:  "image.tag",
									Value: "1.0.0",
								},
							},
						},
					},
					v1alpha1.ApplicationSource{
						Path: "sources/source2",
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{},
		}

		appSource := GetApplicationSource(context.Background(), application, nil)
		assert.NotNil(t, appSource.Helm)
	})

	t.Run("Get application Source for Kustomize from multisource application", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					v1alpha1.ApplicationSource{
						Path: "sources/source1",
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"jannfis/foobar:1.0.0",
							},
						},
					},
					v1alpha1.ApplicationSource{
						Path: "sources/source2",
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{},
		}

		appSource := GetApplicationSource(context.Background(), application, nil)
		assert.NotNil(t, appSource.Kustomize)
	})

	t.Run("Return first Source for not Kustomize neither Helm from multisource application", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					v1alpha1.ApplicationSource{
						Path: "sources/source1",
					},
					v1alpha1.ApplicationSource{
						Path: "sources/source2",
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{},
		}

		appSource := GetApplicationSource(context.Background(), application, nil)
		assert.NotEmpty(t, appSource)
		assert.Equal(t, appSource.Path, "sources/source1")
	})

	// Reproduces the bug from GitHub issue #1096: a multi-source app where the kustomize source
	// has no explicit kustomize: spec field (ArgoCD auto-detects it via kustomization.yaml).
	// Without the Status.SourceTypes alignment second pass, getApplicationSource falls through to
	// the Helm fallback and returns the Redis chart source, causing git credential lookup to fail
	// against a Helm OCI registry URL.
	t.Run("Return kustomize Source from multisource application when kustomize source has no explicit kustomize field", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					// Source 0: implicit kustomize (no kustomize: spec field)
					v1alpha1.ApplicationSource{
						RepoURL:        "git@github.com:organisation/gitops.git",
						Path:           "./deployments/myapp/overlays/staging",
						TargetRevision: "main",
					},
					// Source 1: Helm chart
					v1alpha1.ApplicationSource{
						RepoURL:        "registry-1.docker.io/bitnamicharts",
						Chart:          "redis",
						TargetRevision: "20.11.*",
						Helm: &v1alpha1.ApplicationSourceHelm{
							ValueFiles: []string{"$values/deployments/myapp/base/redis/values.yaml"},
						},
					},
					// Source 2: git values ref (no path, no helm)
					v1alpha1.ApplicationSource{
						RepoURL:        "https://github.com/organisation/gitops.git",
						Ref:            "values",
						TargetRevision: "main",
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				// ArgoCD reports Kustomize for the path-based source even without an explicit kustomize: field
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeKustomize,
					v1alpha1.ApplicationSourceTypeHelm,
					v1alpha1.ApplicationSourceTypeDirectory,
				},
			},
		}

		wbc := &WriteBackConfig{
			Method:        WriteBackGit,
			KustomizeBase: "./deployments/myapp/overlays/staging",
		}

		appSource := GetApplicationSource(context.Background(), application, wbc)
		require.NotNil(t, appSource)
		assert.Equal(t, "git@github.com:organisation/gitops.git", appSource.RepoURL,
			"Expected the git kustomize source, not the Helm chart source")
		assert.Equal(t, "./deployments/myapp/overlays/staging", appSource.Path)
		assert.Nil(t, appSource.Helm, "Should not have returned the Helm source")
	})

}

func Test_GetApplicationSource_SourceHydrator(t *testing.T) {
	t.Run("Get source with Helm config from DrySource", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				SourceHydrator: &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL:        "https://example.com/repo.git",
						Path:           "charts/myapp",
						TargetRevision: "main",
						Helm: &v1alpha1.ApplicationSourceHelm{
							Parameters: []v1alpha1.HelmParameter{{Name: "image.tag", Value: "1.0.0"}},
						},
					},
				},
			},
		}

		appSource := GetApplicationSource(context.Background(), application, nil)
		require.NotNil(t, appSource)
		assert.Equal(t, "https://example.com/repo.git", appSource.RepoURL)
		assert.Equal(t, "charts/myapp", appSource.Path)
		assert.Equal(t, "main", appSource.TargetRevision)
		require.NotNil(t, appSource.Helm)
		assert.Equal(t, "1.0.0", appSource.Helm.Parameters[0].Value)
	})

	t.Run("Get source with Kustomize config from DrySource", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				SourceHydrator: &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL:   "https://example.com/repo.git",
						Path:      "overlays/hub",
						Kustomize: &v1alpha1.ApplicationSourceKustomize{},
					},
				},
			},
		}

		appSource := GetApplicationSource(context.Background(), application, nil)
		require.NotNil(t, appSource)
		assert.NotNil(t, appSource.Kustomize)
	})

	t.Run("Get source from DrySource without explicit type config", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				SourceHydrator: &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL:        "https://example.com/repo.git",
						Path:           "overlays/hub",
						TargetRevision: "main",
					},
				},
			},
		}

		appSource := GetApplicationSource(context.Background(), application, nil)
		require.NotNil(t, appSource)
		assert.Equal(t, "main", appSource.TargetRevision)
		assert.Nil(t, appSource.Helm)
		assert.Nil(t, appSource.Kustomize)
	})

	t.Run("SourceHydrator takes precedence over nil Source", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				Source: nil,
				SourceHydrator: &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL:        "https://example.com/repo.git",
						TargetRevision: "develop",
					},
				},
			},
		}

		appSource := GetApplicationSource(context.Background(), application, nil)
		require.NotNil(t, appSource)
		assert.Equal(t, "develop", appSource.TargetRevision)
	})
}

func Test_GetApplicationSourceType_SourceHydrator(t *testing.T) {
	t.Run("Detect Helm from DrySource", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				SourceHydrator: &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{Helm: &v1alpha1.ApplicationSourceHelm{}},
				},
			},
			Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeDirectory},
		}
		assert.Equal(t, v1alpha1.ApplicationSourceTypeHelm, GetApplicationSourceType(application, nil))
	})

	t.Run("Detect Kustomize from DrySource", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				SourceHydrator: &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{Kustomize: &v1alpha1.ApplicationSourceKustomize{}},
				},
			},
			Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeDirectory},
		}
		assert.Equal(t, v1alpha1.ApplicationSourceTypeKustomize, GetApplicationSourceType(application, nil))
	})

	t.Run("Detect Plugin from DrySource", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				SourceHydrator: &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{Plugin: &v1alpha1.ApplicationSourcePlugin{}},
				},
			},
			Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeDirectory},
		}
		assert.Equal(t, v1alpha1.ApplicationSourceTypePlugin, GetApplicationSourceType(application, nil))
	})

	t.Run("Fall back to Status.SourceType when DrySource has no explicit type", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				SourceHydrator: &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{},
				},
			},
			Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeDirectory},
		}
		assert.Equal(t, v1alpha1.ApplicationSourceTypeDirectory, GetApplicationSourceType(application, nil))
	})

	t.Run("DrySource Helm overrides misleading Status.SourceType Directory", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				SourceHydrator: &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						Helm: &v1alpha1.ApplicationSourceHelm{
							Parameters: []v1alpha1.HelmParameter{{Name: "image.tag", Value: "1.0.0"}},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeDirectory},
		}
		assert.Equal(t, v1alpha1.ApplicationSourceTypeHelm, GetApplicationSourceType(application, nil))
	})
}

// Test_MultiSourceHelmAndKustomize_SourceTypeDetection demonstrates the bug fixed by the
// write-back target check in getApplicationSourceType.
// The bug scenario:
// - Multi-source app has both a Kustomize source and a Helm source
// - Status.SourceTypes lists Kustomize first (e.g., [Kustomize, Helm])
// - User configures write-back to target a Helm values file (e.g., "charts/values.yaml")
// - Without fix: getApplicationSourceType returns Kustomize (first in SourceTypes)
// - With fix: getApplicationSourceType correctly returns Helm (based on .yaml target)
func Test_MultiSourceHelmAndKustomize_SourceTypeDetection(t *testing.T) {
	t.Run("WriteBackConfig targeting helm values file should return Helm source type even when Kustomize is first in SourceTypes", func(t *testing.T) {
		// Create a multi-source application with both Kustomize and Helm sources
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "multi-source-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					// Kustomize source (listed first)
					v1alpha1.ApplicationSource{
						RepoURL: "https://github.com/example/kustomize-repo",
						Path:    "overlays/production",
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"nginx:1.0.0",
							},
						},
					},
					// Helm source (listed second)
					v1alpha1.ApplicationSource{
						RepoURL: "https://github.com/example/helm-repo",
						Path:    "charts/myapp",
						Helm: &v1alpha1.ApplicationSourceHelm{
							Parameters: []v1alpha1.HelmParameter{
								{
									Name:  "image.tag",
									Value: "1.0.0",
								},
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				// Kustomize is listed FIRST - this is the key to triggering the bug
				// Without the fix, getApplicationSourceType would return Kustomize
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeKustomize,
					v1alpha1.ApplicationSourceTypeHelm,
				},
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"nginx:1.0.0"},
				},
			},
		}

		// WriteBackConfig targeting a Helm values file
		// The .yaml suffix should indicate this is a Helm source, not Kustomize
		wbc := &WriteBackConfig{
			Method:    WriteBackGit,
			Target:    "charts/myapp/values.yaml",
			GitRepo:   "https://github.com/example/helm-repo",
			GitBranch: "main",
		}

		// Test GetApplicationSourceType returns Helm (not Kustomize)
		sourceType := GetApplicationSourceType(application, wbc)
		assert.Equal(t, v1alpha1.ApplicationSourceTypeHelm, sourceType,
			"Expected Helm source type when write-back target is a .yaml file, but got %s. "+
				"This indicates the bug where SourceTypes order determines the type instead of the write-back target.",
			sourceType)

		// Test GetApplicationSource returns the Helm source (not the Kustomize source)
		source := GetApplicationSource(context.Background(), application, wbc)
		require.NotNil(t, source, "Expected to get a source")
		assert.NotNil(t, source.Helm, "Expected to get the Helm source, but got a non-Helm source")
		assert.Nil(t, source.Kustomize, "Should not have returned the Kustomize source")
		assert.Equal(t, "charts/myapp", source.Path, "Expected Helm source path")
	})

	t.Run("WriteBackConfig targeting helm values.yml file should return Helm source type", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "multi-source-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					v1alpha1.ApplicationSource{
						RepoURL: "https://github.com/example/kustomize-repo",
						Path:    "overlays/production",
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{"nginx:1.0.0"},
						},
					},
					v1alpha1.ApplicationSource{
						RepoURL: "https://github.com/example/helm-repo",
						Path:    "charts/myapp",
						Helm: &v1alpha1.ApplicationSourceHelm{
							Parameters: []v1alpha1.HelmParameter{
								{Name: "image.tag", Value: "1.0.0"},
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeKustomize,
					v1alpha1.ApplicationSourceTypeHelm,
				},
			},
		}

		// Test with .yml extension
		wbc := &WriteBackConfig{
			Method: WriteBackGit,
			Target: "charts/myapp/values.yml",
		}

		sourceType := GetApplicationSourceType(application, wbc)
		assert.Equal(t, v1alpha1.ApplicationSourceTypeHelm, sourceType,
			"Expected Helm source type for .yml target file")
	})

	t.Run("WriteBackConfig with KustomizeBase should return Kustomize source type regardless of SourceTypes order", func(t *testing.T) {
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "multi-source-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					// Helm source listed first this time
					v1alpha1.ApplicationSource{
						RepoURL: "https://github.com/example/helm-repo",
						Path:    "charts/myapp",
						Helm: &v1alpha1.ApplicationSourceHelm{
							Parameters: []v1alpha1.HelmParameter{
								{Name: "image.tag", Value: "1.0.0"},
							},
						},
					},
					v1alpha1.ApplicationSource{
						RepoURL: "https://github.com/example/kustomize-repo",
						Path:    "overlays/production",
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{"nginx:1.0.0"},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				// Helm is listed first
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeHelm,
					v1alpha1.ApplicationSourceTypeKustomize,
				},
			},
		}

		// WriteBackConfig with KustomizeBase should force Kustomize type
		wbc := &WriteBackConfig{
			Method:        WriteBackGit,
			KustomizeBase: "overlays/production",
		}

		sourceType := GetApplicationSourceType(application, wbc)
		assert.Equal(t, v1alpha1.ApplicationSourceTypeKustomize, sourceType,
			"Expected Kustomize source type when KustomizeBase is set")

		source := GetApplicationSource(context.Background(), application, wbc)
		require.NotNil(t, source)
		assert.NotNil(t, source.Kustomize, "Expected to get the Kustomize source")
		assert.Equal(t, "overlays/production", source.Path)
	})

	t.Run("Default argocd-source override file should NOT be treated as Helm values file", func(t *testing.T) {
		// The fix should exclude .argocd-source-*.yaml files from being treated as Helm values
		application := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "multi-source-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					v1alpha1.ApplicationSource{
						RepoURL: "https://github.com/example/kustomize-repo",
						Path:    "overlays/production",
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{"nginx:1.0.0"},
						},
					},
					v1alpha1.ApplicationSource{
						RepoURL: "https://github.com/example/helm-repo",
						Path:    "charts/myapp",
						Helm:    &v1alpha1.ApplicationSourceHelm{},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeKustomize,
					v1alpha1.ApplicationSourceTypeHelm,
				},
			},
		}

		// Target is the default argocd-source override file, should NOT be treated as Helm
		wbc := &WriteBackConfig{
			Method: WriteBackGit,
			Target: ".argocd-source-multi-source-app.yaml",
		}

		// Without KustomizeBase or a regular .yaml target, it should fall back to SourceTypes order
		sourceType := GetApplicationSourceType(application, wbc)
		// Since SourceTypes has Kustomize first and the target is excluded, it should return Kustomize
		assert.Equal(t, v1alpha1.ApplicationSourceTypeKustomize, sourceType,
			"Default argocd-source override file should not trigger Helm source type detection")
	})
}

func Test_GetHelmParamNames(t *testing.T) {
	t.Run("Get parameter names without symbolic names", func(t *testing.T) {
		name, tag := getHelmParamNames(
			&Image{
				ContainerImage: &image.ContainerImage{
					ImageAlias: "",
				},
				HelmImageName: "image.blub",
				HelmImageTag:  "image.blab"},
		)
		assert.Equal(t, "image.name", name)
		assert.Equal(t, "image.tag", tag)
	})

	t.Run("Find existing image spec", func(t *testing.T) {
		name, tag := getHelmParamNames(
			&Image{
				ContainerImage: &image.ContainerImage{
					ImageAlias: "myimg",
				},
				HelmImageSpec: "image.path",
				HelmImageTag:  "image.tag"},
		)
		assert.Equal(t, "image.path", name)
		assert.Empty(t, tag)
	})

	t.Run("Find existing image name and image tag", func(t *testing.T) {
		name, tag := getHelmParamNames(
			&Image{
				ContainerImage: &image.ContainerImage{
					ImageAlias: "myimg",
				},
				HelmImageName: "image.name",
				HelmImageTag:  "image.tag"},
		)
		assert.Equal(t, "image.name", name)
		assert.Equal(t, "image.tag", tag)
	})

	t.Run("Default image name and image tag with alias", func(t *testing.T) {
		name, tag := getHelmParamNames(
			&Image{
				ContainerImage: &image.ContainerImage{
					ImageAlias: "myimg",
				},
				HelmImageName: "",
				HelmImageTag:  ""},
		)
		assert.Equal(t, common.DefaultHelmImageName, name)
		assert.Equal(t, common.DefaultHelmImageTag, tag)
	})

	t.Run("Image tag only does not get a default image name", func(t *testing.T) {
		name, tag := getHelmParamNames(
			&Image{
				ContainerImage: &image.ContainerImage{
					ImageAlias: "myimg",
				},
				HelmImageTag: "image.tag"},
		)
		assert.Empty(t, name)
		assert.Equal(t, "image.tag", tag)
	})

	t.Run("Image name only does not get a default image tag", func(t *testing.T) {
		name, tag := getHelmParamNames(
			&Image{
				ContainerImage: &image.ContainerImage{
					ImageAlias: "myimg",
				},
				HelmImageName: "image.repository"},
		)
		assert.Equal(t, "image.repository", name)
		assert.Empty(t, tag)
	})

	t.Run("Default image name and image tag with alias and no helm fields", func(t *testing.T) {
		name, tag := getHelmParamNames(
			&Image{
				ContainerImage: &image.ContainerImage{
					ImageAlias: "myimg",
				},
			},
		)
		assert.Equal(t, common.DefaultHelmImageName, name)
		assert.Equal(t, common.DefaultHelmImageTag, tag)
	})

}

func Test_MergeHelmParams(t *testing.T) {
	t.Run("Merge set with existing parameters", func(t *testing.T) {
		srcParams := []v1alpha1.HelmParameter{
			{
				Name:  "someparam",
				Value: "somevalue",
			},
			{
				Name:  "image.name",
				Value: "foobar",
			},
			{
				Name:  "otherparam",
				Value: "othervalue",
			},
			{
				Name:  "image.tag",
				Value: "1.2.3",
			},
		}
		mergeParams := []v1alpha1.HelmParameter{
			{
				Name:  "image.name",
				Value: "foobar",
			},
			{
				Name:  "image.tag",
				Value: "1.2.4",
			},
		}

		dstParams := mergeHelmParams(srcParams, mergeParams)

		param := getHelmParam(dstParams, "someparam")
		require.NotNil(t, param)
		assert.Equal(t, "somevalue", param.Value)

		param = getHelmParam(dstParams, "otherparam")
		require.NotNil(t, param)
		assert.Equal(t, "othervalue", param.Value)

		param = getHelmParam(dstParams, "image.name")
		require.NotNil(t, param)
		assert.Equal(t, "foobar", param.Value)

		param = getHelmParam(dstParams, "image.tag")
		require.NotNil(t, param)
		assert.Equal(t, "1.2.4", param.Value)
	})

	t.Run("Merge set with empty src parameters", func(t *testing.T) {
		srcParams := []v1alpha1.HelmParameter{}
		mergeParams := []v1alpha1.HelmParameter{
			{
				Name:  "image.name",
				Value: "foobar",
			},
			{
				Name:  "image.tag",
				Value: "1.2.4",
			},
		}

		dstParams := mergeHelmParams(srcParams, mergeParams)

		param := getHelmParam(dstParams, "image.name")
		require.NotNil(t, param)
		assert.Equal(t, "foobar", param.Value)

		param = getHelmParam(dstParams, "image.tag")
		require.NotNil(t, param)
		assert.Equal(t, "1.2.4", param.Value)
	})
}

func Test_SetKustomizeImage(t *testing.T) {
	t.Run("Test set Kustomize image parameters on Kustomize app with param already set", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Kustomize: &v1alpha1.ApplicationSourceKustomize{
						Images: v1alpha1.KustomizeImages{
							"jannfis/foobar:1.0.0",
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"jannfis/foobar:1.0.0",
					},
				},
			},
		}
		img := image.NewFromIdentifier("jannfis/foobar:1.0.1")
		wbc := &WriteBackConfig{
			Target: "kustomization:.",
		}
		appImage := &Image{}
		err := SetKustomizeImage(context.Background(), app, img, wbc, appImage)
		require.NoError(t, err)
		require.NotNil(t, app.Spec.Source.Kustomize)
		assert.Len(t, app.Spec.Source.Kustomize.Images, 1)
		assert.Equal(t, v1alpha1.KustomizeImage("jannfis/foobar:1.0.1"), app.Spec.Source.Kustomize.Images[0])
	})

	t.Run("Test set Kustomize image parameters on Kustomize app with no params set", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"jannfis/foobar:1.0.0",
					},
				},
			},
		}
		img := image.NewFromIdentifier("jannfis/foobar:1.0.1")
		appImage := &Image{}
		err := SetKustomizeImage(context.Background(), app, img, nil, appImage)
		require.NoError(t, err)
		require.NotNil(t, app.Spec.Source.Kustomize)
		assert.Len(t, app.Spec.Source.Kustomize.Images, 1)
		assert.Equal(t, v1alpha1.KustomizeImage("jannfis/foobar:1.0.1"), app.Spec.Source.Kustomize.Images[0])
	})

	t.Run("Test set Kustomize image parameters on non-Kustomize app", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Kustomize: &v1alpha1.ApplicationSourceKustomize{
						Images: v1alpha1.KustomizeImages{
							"jannfis/foobar:1.0.0",
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeDirectory,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"jannfis/foobar:1.0.0",
					},
				},
			},
		}
		appImage := &Image{
			KustomizeImageName: "jannfis/foobar:1.0.0",
		}
		img := image.NewFromIdentifier("jannfis/foobar:1.0.1")
		err := SetKustomizeImage(context.Background(), app, img, nil, appImage)
		require.Error(t, err)
	})

	t.Run("Test set Kustomize image parameters with alias name on Kustomize app with param already set", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Kustomize: &v1alpha1.ApplicationSourceKustomize{
						Images: v1alpha1.KustomizeImages{
							"jannfis/foobar:1.0.0",
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"jannfis/foobar:1.0.0",
					},
				},
			},
		}
		img := image.NewFromIdentifier("foobar=jannfis/foobar:1.0.1")
		wbc := &WriteBackConfig{
			Target: "kustomization:.",
		}
		appImage := &Image{
			KustomizeImageName: "foobar",
		}
		err := SetKustomizeImage(context.Background(), app, img, wbc, appImage)
		require.NoError(t, err)
		require.NotNil(t, app.Spec.Source.Kustomize)
		assert.Len(t, app.Spec.Source.Kustomize.Images, 1)
		assert.Equal(t, v1alpha1.KustomizeImage("foobar=jannfis/foobar:1.0.1"), app.Spec.Source.Kustomize.Images[0])
	})

	t.Run("Test set Kustomize image parameters for two aliases sharing the same image name does not collide", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Kustomize: &v1alpha1.ApplicationSourceKustomize{
						Images: v1alpha1.KustomizeImages{
							"service-a=jannfis/foobar:tag-a",
							"service-b=jannfis/foobar:tag-b",
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}
		wbc := &WriteBackConfig{
			Target: "kustomization:.",
		}

		imgA := image.NewFromIdentifier("service-a=jannfis/foobar:tag-a@sha256:digesta")
		appImageA := &Image{KustomizeImageName: "service-a"}
		err := SetKustomizeImage(context.Background(), app, imgA, wbc, appImageA)
		require.NoError(t, err)

		imgB := image.NewFromIdentifier("service-b=jannfis/foobar:tag-b@sha256:digestb")
		appImageB := &Image{KustomizeImageName: "service-b"}
		err = SetKustomizeImage(context.Background(), app, imgB, wbc, appImageB)
		require.NoError(t, err)

		require.NotNil(t, app.Spec.Source.Kustomize)
		require.Len(t, app.Spec.Source.Kustomize.Images, 2)
		assert.Equal(t, v1alpha1.KustomizeImage("service-a=jannfis/foobar:tag-a@sha256:digesta"), app.Spec.Source.Kustomize.Images[0])
		assert.Equal(t, v1alpha1.KustomizeImage("service-b=jannfis/foobar:tag-b@sha256:digestb"), app.Spec.Source.Kustomize.Images[1])
	})

}

func Test_GetKustomizeImage(t *testing.T) {
	t.Run("Test get Kustomize image without alias name", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Kustomize: &v1alpha1.ApplicationSourceKustomize{
						Images: v1alpha1.KustomizeImages{
							"jannfis/foobar:1.0.0",
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}
		appImage := &Image{ContainerImage: image.NewFromIdentifier("jannfis/foobar:1.0.0")}
		result, err := GetKustomizeImage(context.Background(), app, nil, appImage)
		require.NoError(t, err)
		assert.Equal(t, "jannfis/foobar:1.0.0", result)
	})

	t.Run("Test get Kustomize image for two aliases sharing the same image name does not collide", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Kustomize: &v1alpha1.ApplicationSourceKustomize{
						Images: v1alpha1.KustomizeImages{
							"service-a=jannfis/foobar:tag-a",
							"service-b=jannfis/foobar:tag-b",
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}

		appImageA := &Image{
			ContainerImage:     image.NewFromIdentifier("jannfis/foobar:tag-a"),
			KustomizeImageName: "service-a",
		}
		resultA, err := GetKustomizeImage(context.Background(), app, nil, appImageA)
		require.NoError(t, err)
		assert.Equal(t, "service-a=jannfis/foobar:tag-a", resultA)

		appImageB := &Image{
			ContainerImage:     image.NewFromIdentifier("jannfis/foobar:tag-b"),
			KustomizeImageName: "service-b",
		}
		resultB, err := GetKustomizeImage(context.Background(), app, nil, appImageB)
		require.NoError(t, err)
		assert.Equal(t, "service-b=jannfis/foobar:tag-b", resultB)
	})

	t.Run("Test set Kustomize image on SourceHydrator app persists into DrySource", func(t *testing.T) {
		// Same persistence problem as the Helm case in issue #1809: with
		// DrySource.Kustomize nil, SetKustomizeImage allocates onto the
		// ApplicationSource that getApplicationSource synthesized from DrySource.
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "hydrator-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				SourceHydrator: &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{RepoURL: "https://example.com/repo.git", Path: "base"},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeDirectory,
				Summary:    v1alpha1.ApplicationSummary{Images: []string{"jannfis/foobar:1.0.0"}},
			},
		}

		wbc := &WriteBackConfig{Method: WriteBackGit, KustomizeBase: "base"}
		err := SetKustomizeImage(context.Background(), app,
			image.NewFromIdentifier("foobar=jannfis/foobar:1.0.1"), wbc,
			&Image{ContainerImage: image.NewFromIdentifier("jannfis/foobar:1.0.0")})
		require.NoError(t, err)

		require.NotNil(t, app.Spec.SourceHydrator.DrySource.Kustomize, "merged Kustomize image must persist into DrySource")
		assert.Contains(t, app.Spec.SourceHydrator.DrySource.Kustomize.Images, v1alpha1.KustomizeImage("jannfis/foobar:1.0.1"))

		appSource := GetApplicationSource(context.Background(), app, wbc)
		require.NotNil(t, appSource.Kustomize)
		assert.Contains(t, appSource.Kustomize.Images, v1alpha1.KustomizeImage("jannfis/foobar:1.0.1"))
	})
}

func Test_SetHelmImage(t *testing.T) {
	t.Run("Test set Helm image parameters on Helm app with existing parameters", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:  "image.tag",
								Value: "1.0.0",
							},
							{
								Name:  "image.name",
								Value: "jannfis/foobar",
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"jannfis/foobar:1.0.0",
					},
				},
			},
		}

		img := image.NewFromIdentifier("foobar=jannfis/foobar:1.0.1")
		wbc := &WriteBackConfig{
			Target: "helmvalues:.",
		}
		appImage := &Image{
			HelmImageName: "image.name",
			HelmImageTag:  "image.tag",
		}
		err := SetHelmImage(context.Background(), app, img, wbc, appImage)
		require.NoError(t, err)
		require.NotNil(t, app.Spec.Source.Helm)
		assert.Len(t, app.Spec.Source.Helm.Parameters, 2)

		// Find correct parameter
		var tagParam v1alpha1.HelmParameter
		for _, p := range app.Spec.Source.Helm.Parameters {
			if p.Name == "image.tag" {
				tagParam = p
				break
			}
		}
		assert.Equal(t, "1.0.1", tagParam.Value)
	})

	// An image that only tracks the tag must not have an image.name parameter
	// invented for it - see https://github.com/argoproj-labs/argocd-image-updater/issues/1873
	t.Run("Test set Helm image parameters for an image that only configures the tag", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Helm: &v1alpha1.ApplicationSourceHelm{},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"jannfis/foobar:1.0.0"},
				},
			},
		}

		img := image.NewFromIdentifier("foobar=jannfis/foobar:1.0.1")
		wbc := &WriteBackConfig{Target: "helmvalues:."}
		appImage := &Image{HelmImageTag: "frontend.image.tag"}

		err := SetHelmImage(context.Background(), app, img, wbc, appImage)
		require.NoError(t, err)
		require.NotNil(t, app.Spec.Source.Helm)
		require.Len(t, app.Spec.Source.Helm.Parameters, 1)
		assert.Equal(t, "frontend.image.tag", app.Spec.Source.Helm.Parameters[0].Name)
		assert.Equal(t, "1.0.1", app.Spec.Source.Helm.Parameters[0].Value)
	})

	t.Run("Test set Helm image parameters on Helm app without existing parameters", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Helm: &v1alpha1.ApplicationSourceHelm{},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"jannfis/foobar:1.0.0",
					},
				},
			},
		}

		img := image.NewFromIdentifier("foobar=jannfis/foobar:1.0.1")
		wbc := &WriteBackConfig{
			Target: "helmvalues:.",
		}
		appImage := &Image{
			HelmImageName: "image.name",
			HelmImageTag:  "image.tag",
		}
		err := SetHelmImage(context.Background(), app, img, wbc, appImage)
		require.NoError(t, err)
		require.NotNil(t, app.Spec.Source.Helm)
		assert.Len(t, app.Spec.Source.Helm.Parameters, 2)

		// Find correct parameter
		var tagParam v1alpha1.HelmParameter
		for _, p := range app.Spec.Source.Helm.Parameters {
			if p.Name == "image.tag" {
				tagParam = p
				break
			}
		}
		assert.Equal(t, "1.0.1", tagParam.Value)
	})

	t.Run("Test set Helm image parameters on Helm app with different parameters", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:  "image.tag",
								Value: "1.0.0",
							},
							{
								Name:  "image.name",
								Value: "jannfis/dummy",
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"jannfis/foobar:1.0.0",
					},
				},
			},
		}

		img := image.NewFromIdentifier("foobar=jannfis/foobar:1.0.1")
		wbc := &WriteBackConfig{
			Target: "helmvalues:.",
		}
		appImage := &Image{
			HelmImageName: "foobar.image.name",
			HelmImageTag:  "foobar.image.tag",
		}
		err := SetHelmImage(context.Background(), app, img, wbc, appImage)
		require.NoError(t, err)
		require.NotNil(t, app.Spec.Source.Helm)
		assert.Len(t, app.Spec.Source.Helm.Parameters, 4)

		// Find correct parameter
		var tagParam v1alpha1.HelmParameter
		for _, p := range app.Spec.Source.Helm.Parameters {
			if p.Name == "foobar.image.tag" {
				tagParam = p
				break
			}
		}
		assert.Equal(t, "1.0.1", tagParam.Value)
	})

	t.Run("Test set Helm image parameters on non Helm app", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"jannfis/foobar:1.0.0",
					},
				},
			},
		}

		img := image.NewFromIdentifier("foobar=jannfis/foobar:1.0.1")
		wbc := &WriteBackConfig{
			Target: "kustomization:.",
		}
		appImage := &Image{
			HelmImageName: "foobar.image.name",
			HelmImageTag:  "foobar.image.tag",
		}
		err := SetHelmImage(context.Background(), app, img, wbc, appImage)
		require.Error(t, err)
	})

	t.Run("Test set Helm image with empty tag preserves existing tag (issue #1351)", func(t *testing.T) {
		// This test verifies the fix for issue #1351:
		// https://github.com/argoproj-labs/argocd-image-updater/issues/1351
		//
		// Scenario from the issue:
		// - User has a Helm application with global.image.tag set to "mq@sha256:123456"
		// - ImageUpdater CRD specifies:
		//   - imageName: "example-registry/docker/frontend-partners" (NO TAG!)
		//   - forceUpdate: true
		//   - updateStrategy: digest
		// - Bug: SetHelmImage was setting global.image.tag to empty string "",
		//   causing "invalid reference format" error when parsing "example-registry/docker/frontend-partners:"
		// - Fix: When the new image has no tag, preserve the existing tag parameter value
		//
		// This test simulates the SetHelmImage call with an image that has no tag
		// and verifies the existing tag parameter is NOT overwritten with empty string.
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "frontend-partners",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:  "global.image.tag",
								Value: "mq@sha256:123456", // Existing tag from the issue
							},
							{
								Name:  "global.image.name",
								Value: "example-registry/docker/frontend-partners",
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					// Empty - simulating a Job that doesn't appear in app status
					Images: []string{},
				},
			},
		}

		// Create an image WITHOUT a tag - exactly as in the issue
		// User specified: imageName: "example-registry/docker/frontend-partners"
		img := image.NewFromIdentifier("example-registry/docker/frontend-partners")
		wbc := &WriteBackConfig{
			Target: "helmvalues:.",
		}
		appImage := &Image{
			HelmImageName: "global.image.name",
			HelmImageTag:  "global.image.tag",
		}
		err := SetHelmImage(context.Background(), app, img, wbc, appImage)
		require.NoError(t, err)
		require.NotNil(t, app.Spec.Source.Helm)

		// Find the tag parameter - it should still have the original value
		var tagParam *v1alpha1.HelmParameter
		for i, p := range app.Spec.Source.Helm.Parameters {
			if p.Name == "global.image.tag" {
				tagParam = &app.Spec.Source.Helm.Parameters[i]
				break
			}
		}

		// CRITICAL: The tag parameter should still exist with its original value "mq@sha256:123456"
		// Before the fix, this would be "" causing "invalid reference format" error
		require.NotNil(t, tagParam, "Tag parameter should be preserved")
		assert.Equal(t, "mq@sha256:123456", tagParam.Value, "Existing tag value should not be overwritten with empty string")
	})

	t.Run("Test set Helm image parameters on SourceHydrator app persists into DrySource", func(t *testing.T) {
		// Leave DrySource.Helm nil to exercise allocation of a new Helm config.
		// The update must remain visible through a fresh GetApplicationSource call.
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "hydrator-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				SourceHydrator: &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL: "https://example.com/repo.git",
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeDirectory,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"jannfis/foobar:1.0.0",
					},
				},
			},
		}

		img := image.NewFromIdentifier("foobar=jannfis/foobar:1.0.1")
		wbc := &WriteBackConfig{
			// Target holds the resolved path, not the raw "helmvalues:" annotation value.
			Target: "./values.yaml",
		}
		appImage := &Image{
			HelmImageName: "image.name",
			HelmImageTag:  "image.tag",
		}
		err := SetHelmImage(context.Background(), app, img, wbc, appImage)
		require.NoError(t, err)

		require.NotNil(t, app.Spec.SourceHydrator.DrySource.Helm, "merged Helm parameters must persist into DrySource")
		tagParam := getHelmParam(app.Spec.SourceHydrator.DrySource.Helm.Parameters, "image.tag")
		require.NotNil(t, tagParam)
		assert.Equal(t, "1.0.1", tagParam.Value)

		// A subsequent, independent read of the application source (e.g. from
		// marshalParamsOverride computing the write-back diff) must observe the
		// merged parameter instead of falling back to the stale live tag.
		appSource := GetApplicationSource(context.Background(), app, wbc)
		tagParam = getHelmParam(appSource.Helm.Parameters, "image.tag")
		require.NotNil(t, tagParam)
		assert.Equal(t, "1.0.1", tagParam.Value)
	})

}

func Test_SetPluginImage(t *testing.T) {
	t.Run("Set plugin image with separate name and tag env vars", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Plugin: &v1alpha1.ApplicationSourcePlugin{
						Name: "helmfile",
						Env: v1alpha1.Env{
							{Name: "REDIS_IMAGE_NAME", Value: "myregistry/redis"},
							{Name: "REDIS_IMAGE_TAG", Value: "6.0.0"},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
			},
		}

		img := image.NewFromIdentifier("redis=myregistry/redis:7.0.0")
		wbc := &WriteBackConfig{Method: WriteBackGit}
		appImage := &Image{PluginEnvName: "REDIS_IMAGE_NAME", PluginEnvTag: "REDIS_IMAGE_TAG"}

		err := SetPluginImage(context.Background(), app, img, wbc, appImage)
		require.NoError(t, err)
		require.NotNil(t, app.Spec.Source.Plugin)

		assert.Equal(t, "myregistry/redis", getPluginEnv(app.Spec.Source.Plugin.Env, "REDIS_IMAGE_NAME"))
		assert.Equal(t, "7.0.0", getPluginEnv(app.Spec.Source.Plugin.Env, "REDIS_IMAGE_TAG"))
	})

	t.Run("Set plugin image with spec env var", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Plugin: &v1alpha1.ApplicationSourcePlugin{
						Name: "helmfile",
						Env: v1alpha1.Env{
							{Name: "REDIS_IMAGE", Value: "myregistry/redis:6.0.0"},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
			},
		}

		img := image.NewFromIdentifier("redis=myregistry/redis:7.0.0")
		wbc := &WriteBackConfig{Method: WriteBackGit}
		appImage := &Image{PluginEnvSpec: "REDIS_IMAGE"}

		err := SetPluginImage(context.Background(), app, img, wbc, appImage)
		require.NoError(t, err)
		assert.Equal(t, "myregistry/redis:7.0.0", getPluginEnv(app.Spec.Source.Plugin.Env, "REDIS_IMAGE"))
	})

	t.Run("Set plugin image when plugin source is nil", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
			},
		}

		img := image.NewFromIdentifier("redis=myregistry/redis:7.0.0")
		wbc := &WriteBackConfig{Method: WriteBackGit}
		appImage := &Image{PluginEnvName: "IMAGE_NAME", PluginEnvTag: "IMAGE_TAG"}

		err := SetPluginImage(context.Background(), app, img, wbc, appImage)
		require.NoError(t, err)
		require.NotNil(t, app.Spec.Source.Plugin)
		assert.Equal(t, "myregistry/redis", getPluginEnv(app.Spec.Source.Plugin.Env, "IMAGE_NAME"))
		assert.Equal(t, "7.0.0", getPluginEnv(app.Spec.Source.Plugin.Env, "IMAGE_TAG"))
	})

	t.Run("Set plugin image on SourceHydrator app persists into DrySource", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "hydrator-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				SourceHydrator: &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL: "https://example.com/repo.git",
						Plugin:  &v1alpha1.ApplicationSourcePlugin{Name: "helmfile"},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeDirectory},
		}

		wbc := &WriteBackConfig{Method: WriteBackApplication}
		err := SetPluginImage(context.Background(), app,
			image.NewFromIdentifier("redis=myregistry/redis:7.0.0"), wbc,
			&Image{PluginEnvName: "IMAGE_NAME", PluginEnvTag: "IMAGE_TAG"})
		require.NoError(t, err)

		ds := app.Spec.SourceHydrator.DrySource
		require.NotNil(t, ds.Plugin)
		assert.Equal(t, "myregistry/redis", getPluginEnv(ds.Plugin.Env, "IMAGE_NAME"))
		assert.Equal(t, "7.0.0", getPluginEnv(ds.Plugin.Env, "IMAGE_TAG"))
	})
}

// A plugin SourceHydrator app with git write-back serializes images that use
// manifestTargets.helm through SetHelmImage (see getApplicationType), which stages
// parameters into DrySource.Helm. Classification must keep reporting Plugin so that a
// later image using manifestTargets.plugin is still handled by Set/GetPluginImage -
// otherwise, whether an image gets updated depends on the order images are processed in.
func Test_SourceHydratorPluginApp_StaysPluginAfterHelmStaging(t *testing.T) {
	app := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "hydrator-app", Namespace: "testns"},
		Spec: v1alpha1.ApplicationSpec{
			SourceHydrator: &v1alpha1.SourceHydrator{
				DrySource: v1alpha1.DrySource{
					RepoURL: "https://example.com/repo.git",
					Plugin:  &v1alpha1.ApplicationSourcePlugin{Name: "helmfile"},
				},
			},
		},
		Status: v1alpha1.ApplicationStatus{
			SourceType: v1alpha1.ApplicationSourceTypeDirectory,
			Summary:    v1alpha1.ApplicationSummary{Images: []string{"nginx:1.0.0", "redis:2.0.0"}},
		},
	}

	wbc := &WriteBackConfig{Method: WriteBackGit, Target: ".argocd-source-hydrator-app.yaml"}
	require.Equal(t, v1alpha1.ApplicationSourceTypePlugin, GetApplicationSourceType(app, wbc))

	helmImage := &Image{
		ContainerImage: image.NewFromIdentifier("nginx=nginx:1.0.0"),
		HelmImageName:  "image.name",
		HelmImageTag:   "image.tag",
	}
	require.NoError(t, setAppImage(context.Background(), app,
		image.NewFromIdentifier("nginx=nginx:1.1.0"), wbc, helmImage))
	require.NotNil(t, app.Spec.SourceHydrator.DrySource.Helm)

	assert.Equal(t, v1alpha1.ApplicationSourceTypePlugin, GetApplicationSourceType(app, wbc),
		"staged Helm parameters must not reclassify a plugin app")

	pluginImage := &Image{
		ContainerImage: image.NewFromIdentifier("redis=redis:2.0.0"),
		PluginEnvName:  "REDIS_NAME",
		PluginEnvTag:   "REDIS_TAG",
	}
	require.NoError(t, setAppImage(context.Background(), app,
		image.NewFromIdentifier("redis=redis:2.1.0"), wbc, pluginImage))
	assert.Equal(t, "redis", getPluginEnv(app.Spec.SourceHydrator.DrySource.Plugin.Env, "REDIS_NAME"))
	assert.Equal(t, "2.1.0", getPluginEnv(app.Spec.SourceHydrator.DrySource.Plugin.Env, "REDIS_TAG"))

	t.Run("Test set Helm image on multi-source app with matching ChartName", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					{
						RepoURL: "https://github.com/org/manifests",
						Path:    "k8s/",
					},
					{
						RepoURL: "https://charts.example.com",
						Chart:   "my-app",
						Helm: &v1alpha1.ApplicationSourceHelm{
							Parameters: []v1alpha1.HelmParameter{
								{Name: "image.tag", Value: "1.0.0"},
								{Name: "image.name", Value: "jannfis/foobar"},
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeDirectory,
					v1alpha1.ApplicationSourceTypeHelm,
				},
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"jannfis/foobar:1.0.0"},
				},
			},
		}

		img := image.NewFromIdentifier("foobar=jannfis/foobar:1.0.1")
		wbc := &WriteBackConfig{Target: "helmvalues:."}
		appImage := &Image{
			HelmSourceIndex: -1,
			HelmChartName:   "my-app",
			HelmImageName:   "image.name",
			HelmImageTag:    "image.tag",
		}
		err := SetHelmImage(context.Background(), app, img, wbc, appImage)
		require.NoError(t, err)

		// Only the second source (my-app chart) should be updated
		require.NotNil(t, app.Spec.Sources[1].Helm)
		var tagParam v1alpha1.HelmParameter
		for _, p := range app.Spec.Sources[1].Helm.Parameters {
			if p.Name == "image.tag" {
				tagParam = p
				break
			}
		}
		assert.Equal(t, "1.0.1", tagParam.Value)

		// First source should be untouched (no Helm block)
		assert.Nil(t, app.Spec.Sources[0].Helm)
	})

	t.Run("Test set Helm image on multi-source app with non-existent ChartName returns error", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					{
						RepoURL: "https://charts.example.com",
						Chart:   "my-app",
						Helm:    &v1alpha1.ApplicationSourceHelm{},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeHelm,
				},
			},
		}

		img := image.NewFromIdentifier("foobar=jannfis/foobar:1.0.1")
		wbc := &WriteBackConfig{Target: "helmvalues:."}
		appImage := &Image{
			HelmSourceIndex: -1,
			HelmChartName:   "does-not-exist",
			HelmImageName:   "image.name",
			HelmImageTag:    "image.tag",
		}
		err := SetHelmImage(context.Background(), app, img, wbc, appImage)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does-not-exist")
	})

	t.Run("Test set Helm image on multi-source app using SourceIndex", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					{
						RepoURL: "https://git.example.com",
						Path:    ".",
					},
					{
						RepoURL: "https://charts.example.com",
						Chart:   "my-app",
						Helm:    &v1alpha1.ApplicationSourceHelm{},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeDirectory,
					v1alpha1.ApplicationSourceTypeHelm,
				},
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"jannfis/foobar:1.0.0"},
				},
			},
		}

		img := image.NewFromIdentifier("foobar=jannfis/foobar:1.0.1")
		wbc := &WriteBackConfig{Target: "helmvalues:."}
		appImage := &Image{
			HelmSourceIndex: 1,
			HelmImageName:   "image.name",
			HelmImageTag:    "image.tag",
		}
		err := SetHelmImage(context.Background(), app, img, wbc, appImage)
		require.NoError(t, err)

		require.NotNil(t, app.Spec.Sources[1].Helm)
		var tagParam v1alpha1.HelmParameter
		for _, p := range app.Spec.Sources[1].Helm.Parameters {
			if p.Name == "image.tag" {
				tagParam = p
				break
			}
		}
		assert.Equal(t, "1.0.1", tagParam.Value)
		assert.Nil(t, app.Spec.Sources[0].Helm)
	})

	t.Run("Test set Helm image disambiguates duplicate chart names via SourceIndex", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					{
						RepoURL: "https://charts.example.com",
						Chart:   "my-app",
						Helm: &v1alpha1.ApplicationSourceHelm{
							Parameters: []v1alpha1.HelmParameter{
								{Name: "image.tag", Value: "1.0.0"},
							},
						},
					},
					{
						RepoURL: "https://charts.example.com",
						Chart:   "my-app",
						Helm:    &v1alpha1.ApplicationSourceHelm{},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeHelm,
					v1alpha1.ApplicationSourceTypeHelm,
				},
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"jannfis/foobar:1.0.0"},
				},
			},
		}

		img := image.NewFromIdentifier("foobar=jannfis/foobar:1.0.1")
		wbc := &WriteBackConfig{Target: "helmvalues:."}
		appImage := &Image{
			HelmSourceIndex: 1, // target the second source, not the first
			HelmImageName:   "image.name",
			HelmImageTag:    "image.tag",
		}
		err := SetHelmImage(context.Background(), app, img, wbc, appImage)
		require.NoError(t, err)

		// index 1 should be updated
		var idx1Tag v1alpha1.HelmParameter
		for _, p := range app.Spec.Sources[1].Helm.Parameters {
			if p.Name == "image.tag" {
				idx1Tag = p
				break
			}
		}
		assert.Equal(t, "1.0.1", idx1Tag.Value)

		// index 0 should be untouched
		var idx0Tag v1alpha1.HelmParameter
		for _, p := range app.Spec.Sources[0].Helm.Parameters {
			if p.Name == "image.tag" {
				idx0Tag = p
				break
			}
		}
		assert.Equal(t, "1.0.0", idx0Tag.Value)
	})

	t.Run("Test set Helm image with out-of-range SourceIndex returns error", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					{
						RepoURL: "https://charts.example.com",
						Chart:   "my-app",
						Helm:    &v1alpha1.ApplicationSourceHelm{},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeHelm,
				},
			},
		}

		img := image.NewFromIdentifier("foobar=jannfis/foobar:1.0.1")
		wbc := &WriteBackConfig{Target: "helmvalues:."}
		appImage := &Image{
			HelmSourceIndex: 5,
			HelmImageName:   "image.name",
			HelmImageTag:    "image.tag",
		}
		err := SetHelmImage(context.Background(), app, img, wbc, appImage)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "out of range")
	})

	t.Run("Test set Helm image with SourceIndex pointing to non-Helm source returns error", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					{
						RepoURL: "https://git.example.com",
						Path:    "k8s/",
					},
					{
						RepoURL: "https://charts.example.com",
						Chart:   "my-app",
						Helm:    &v1alpha1.ApplicationSourceHelm{},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeDirectory,
					v1alpha1.ApplicationSourceTypeHelm,
				},
			},
		}

		img := image.NewFromIdentifier("foobar=jannfis/foobar:1.0.1")
		wbc := &WriteBackConfig{Target: "helmvalues:."}
		appImage := &Image{
			HelmSourceIndex: 0, // points to the Git source, not Helm
			HelmImageName:   "image.name",
			HelmImageTag:    "image.tag",
		}
		err := SetHelmImage(context.Background(), app, img, wbc, appImage)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a Helm source")
	})

	t.Run("Test SourceIndex takes precedence over ChartName in multi-source app", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					{
						RepoURL: "https://charts.example.com",
						Chart:   "my-app",
						Helm:    &v1alpha1.ApplicationSourceHelm{},
					},
					{
						RepoURL: "https://charts.example.com",
						Chart:   "my-app",
						Helm:    &v1alpha1.ApplicationSourceHelm{},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeHelm,
					v1alpha1.ApplicationSourceTypeHelm,
				},
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"jannfis/foobar:1.0.0"},
				},
			},
		}

		img := image.NewFromIdentifier("foobar=jannfis/foobar:1.0.1")
		wbc := &WriteBackConfig{Target: "helmvalues:."}
		appImage := &Image{
			HelmSourceIndex: 1,
			HelmChartName:   "my-app", // would match both; SourceIndex should win and pick index 1
			HelmImageName:   "image.name",
			HelmImageTag:    "image.tag",
		}
		err := SetHelmImage(context.Background(), app, img, wbc, appImage)
		require.NoError(t, err)

		// index 1 should be updated
		var idx1Tag v1alpha1.HelmParameter
		for _, p := range app.Spec.Sources[1].Helm.Parameters {
			if p.Name == "image.tag" {
				idx1Tag = p
				break
			}
		}
		assert.Equal(t, "1.0.1", idx1Tag.Value)

		// index 0 should be untouched
		assert.Empty(t, app.Spec.Sources[0].Helm.Parameters)
	})

	t.Run("Test set Helm image on single-source app ignores ChartName and uses existing logic", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{Name: "image.tag", Value: "1.0.0"},
							{Name: "image.name", Value: "jannfis/foobar"},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"jannfis/foobar:1.0.0"},
				},
			},
		}

		img := image.NewFromIdentifier("foobar=jannfis/foobar:1.0.1")
		wbc := &WriteBackConfig{Target: "helmvalues:."}
		appImage := &Image{
			HelmChartName: "my-app", // set but should be ignored for single-source
			HelmImageName: "image.name",
			HelmImageTag:  "image.tag",
		}
		err := SetHelmImage(context.Background(), app, img, wbc, appImage)
		require.NoError(t, err)
		require.NotNil(t, app.Spec.Source.Helm)

		var tagParam v1alpha1.HelmParameter
		for _, p := range app.Spec.Source.Helm.Parameters {
			if p.Name == "image.tag" {
				tagParam = p
				break
			}
		}
		assert.Equal(t, "1.0.1", tagParam.Value)
	})
}

func Test_GetPluginImage(t *testing.T) {
	t.Run("Get plugin image with separate name and tag", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Plugin: &v1alpha1.ApplicationSourcePlugin{
						Env: v1alpha1.Env{
							{Name: "IMAGE_NAME", Value: "myregistry/redis"},
							{Name: "IMAGE_TAG", Value: "7.0.0"},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
			},
		}

		wbc := &WriteBackConfig{Method: WriteBackGit}
		appImage := &Image{PluginEnvName: "IMAGE_NAME", PluginEnvTag: "IMAGE_TAG"}

		result, err := GetPluginImage(context.Background(), app, wbc, appImage)
		require.NoError(t, err)
		assert.Equal(t, "myregistry/redis:7.0.0", result)
	})

	t.Run("Get plugin image with spec", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Plugin: &v1alpha1.ApplicationSourcePlugin{
						Env: v1alpha1.Env{
							{Name: "REDIS_IMAGE", Value: "myregistry/redis:7.0.0"},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
			},
		}

		wbc := &WriteBackConfig{Method: WriteBackGit}
		appImage := &Image{PluginEnvSpec: "REDIS_IMAGE"}

		result, err := GetPluginImage(context.Background(), app, wbc, appImage)
		require.NoError(t, err)
		assert.Equal(t, "myregistry/redis:7.0.0", result)
	})

	t.Run("Get plugin image when plugin is nil", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-app",
				Namespace: "testns",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
			},
		}

		wbc := &WriteBackConfig{Method: WriteBackGit}
		appImage := &Image{PluginEnvName: "IMAGE_NAME", PluginEnvTag: "IMAGE_TAG"}

		result, err := GetPluginImage(context.Background(), app, wbc, appImage)
		require.NoError(t, err)
		assert.Equal(t, "", result)
	})

}

func TestKubernetesClient(t *testing.T) {
	app1 := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "test-app1", Namespace: "testns"},
	}
	app2 := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "test-app2", Namespace: "testns"},
	}

	// Create the fake client and pre-load it with test applications
	k8sClient, err := newTestK8sClient(app1, app2)
	require.NoError(t, err)

	t.Run("Get application successful", func(t *testing.T) {
		app, err := k8sClient.GetApplication(context.Background(), "testns", "test-app1")
		require.NoError(t, err)
		assert.Equal(t, "test-app1", app.GetName())
	})

	t.Run("Get application not found", func(t *testing.T) {
		_, err := k8sClient.GetApplication(context.Background(), "test-ns-non-existent", "test-app-non-existent")
		require.Error(t, err)
		assert.True(t, errors.IsNotFound(err), "error should be a 'Not Found' error")
	})
}

// Assisted-by: Gemini AI
func TestKubernetesClientUpdateSpec(t *testing.T) {
	t.Run("Successful update of an application spec", func(t *testing.T) {
		// Initial state of the application
		initialApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL: "https://github.com/original/repo", // Original value
				},
			},
		}

		// Create a client pre-loaded with this application
		fakeClient, err := newTestK8sClient(initialApp)
		require.NoError(t, err)

		// Define the update request
		appName := "test-app"
		appNamespace := "testns"
		updateRequest := &application.ApplicationUpdateSpecRequest{
			Name:         &appName,
			AppNamespace: &appNamespace,
			Spec: &v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL: "https://github.com/updated/repo", // New value
				},
			},
		}

		// Call the UpdateSpec method
		updatedSpec, err := fakeClient.UpdateSpec(context.Background(), updateRequest, nil)
		require.NoError(t, err)
		// Assert that the returned spec has the new value
		assert.Equal(t, "https://github.com/updated/repo", updatedSpec.Source.RepoURL)

		// Also, verify the object in the fake cluster was actually updated
		updatedApp, err := fakeClient.GetApplication(context.Background(), "testns", "test-app")
		require.NoError(t, err)
		assert.Equal(t, "https://github.com/updated/repo", updatedApp.Spec.Source.RepoURL)
	})

	t.Run("UpdateSpec errors - application not found", func(t *testing.T) {
		// Create a client with NO initial applications
		fakeClient, err := newTestK8sClient()
		require.NoError(t, err)

		appName := "non-existent-app"
		appNamespace := "testns"
		updateRequest := &application.ApplicationUpdateSpecRequest{
			Name:         &appName,
			AppNamespace: &appNamespace,
			Spec:         &v1alpha1.ApplicationSpec{},
		}

		_, err = fakeClient.UpdateSpec(context.Background(), updateRequest, nil)
		require.Error(t, err)
		assert.True(t, errors.IsNotFound(err), "error should be a 'Not Found' error because Get fails")
	})

	t.Run("Successful update after conflict retry", func(t *testing.T) {
		// Initial state of the application
		initialApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL: "https://github.com/original/repo",
				},
			},
		}

		// Create a client pre-loaded with this application
		fakeClient, err := newTestK8sClient(initialApp)
		require.NoError(t, err)

		// Create a custom client that will simulate a conflict on the first update attempt
		conflictClient := &conflictSimulatingClient{
			ArgoCDK8sClient: *fakeClient,
			attempts:        0,
			maxConflicts:    1, // Will conflict once, then succeed
		}

		// Define the update request
		appName := "test-app"
		appNamespace := "testns"
		updateRequest := &application.ApplicationUpdateSpecRequest{
			Name:         &appName,
			AppNamespace: &appNamespace,
			Spec: &v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL: "https://github.com/argoproj/argocd-example-apps",
				},
			},
		}

		// Call the UpdateSpec method
		updatedSpec, err := conflictClient.UpdateSpec(context.Background(), updateRequest, nil)
		require.NoError(t, err)
		assert.Equal(t, "https://github.com/argoproj/argocd-example-apps", updatedSpec.Source.RepoURL)
		assert.Equal(t, 2, conflictClient.attempts, "Should have attempted 2 times (1 conflict + 1 success)")
	})

	t.Run("UpdateSpec errors - conflict failing retries", func(t *testing.T) {
		// Initial state of the application
		initialApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL: "https://github.com/original/repo",
				},
			},
		}

		// Create a client pre-loaded with this application
		fakeClient, err := newTestK8sClient(initialApp)
		require.NoError(t, err)

		// Create a custom client that will always conflict
		conflictClient := &conflictSimulatingClient{
			ArgoCDK8sClient: *fakeClient,
			attempts:        0,
			maxConflicts:    10, // Will always conflict, exceeding retry limit
		}

		appName := "test-app"
		appNamespace := "testns"
		updateRequest := &application.ApplicationUpdateSpecRequest{
			Name:         &appName,
			AppNamespace: &appNamespace,
			Spec: &v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL: "https://github.com/updated/repo",
				},
			},
		}

		_, err = conflictClient.UpdateSpec(context.Background(), updateRequest, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to update application spec for test-app after retries")
		assert.True(t, conflictClient.attempts > 1, "Should have attempted multiple times before giving up")
	})

	t.Run("UpdateSpec errors - non-conflict update error", func(t *testing.T) {
		// Initial state of the application
		initialApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL: "https://github.com/original/repo",
				},
			},
		}

		// Create a client pre-loaded with this application
		fakeClient, err := newTestK8sClient(initialApp)
		require.NoError(t, err)

		// Create a custom client that will return a non-conflict error
		errorClient := &errorSimulatingClient{
			ArgoCDK8sClient: *fakeClient,
			updateError:     fmt.Errorf("non-conflict error"),
		}

		appName := "test-app"
		appNamespace := "testns"
		updateRequest := &application.ApplicationUpdateSpecRequest{
			Name:         &appName,
			AppNamespace: &appNamespace,
			Spec: &v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL: "https://github.com/updated/repo",
				},
			},
		}

		_, err = errorClient.UpdateSpec(context.Background(), updateRequest, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to update application spec for test-app after retries")
		assert.Contains(t, err.Error(), "non-conflict error")
	})
}

// helmApp returns a Helm application with an image tag parameter, used by the
// UpdateSpec tests that pass a baseline spec.
func helmApp(tag string) *v1alpha1.Application {
	limit := int64(10)
	return &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
		Spec: v1alpha1.ApplicationSpec{
			Project:              "default",
			RevisionHistoryLimit: &limit,
			Destination:          v1alpha1.ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "old-ns"},
			Source: &v1alpha1.ApplicationSource{
				RepoURL: "https://github.com/example/repo",
				Helm: &v1alpha1.ApplicationSourceHelm{
					Parameters: []v1alpha1.HelmParameter{
						{Name: "image.name", Value: "nginx"},
						{Name: "image.tag", Value: tag},
					},
				},
			},
		},
	}
}

func updateSpecRequest(spec *v1alpha1.ApplicationSpec) *application.ApplicationUpdateSpecRequest {
	appName := "test-app"
	appNamespace := "testns"
	return &application.ApplicationUpdateSpecRequest{Name: &appName, AppNamespace: &appNamespace, Spec: spec}
}

// concurrentWriteClient changes the live Application through the underlying
// client right before the first Update, simulating another client writing in
// between, and reports a conflict for that first Update.
type concurrentWriteClient struct {
	ArgoCDK8sClient
	mutate  func(app *v1alpha1.Application)
	updates int
}

func (c *concurrentWriteClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	c.updates++
	if c.updates == 1 {
		live := &v1alpha1.Application{}
		if err := c.ArgoCDK8sClient.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
			return err
		}
		c.mutate(live)
		if err := c.ArgoCDK8sClient.Update(ctx, live); err != nil {
			return err
		}
		return errors.NewConflict(v1alpha1.Resource("applications"), obj.GetName(), fmt.Errorf("conflict"))
	}
	return c.ArgoCDK8sClient.Update(ctx, obj, opts...)
}

func TestKubernetesClientUpdateSpecWithBaseline(t *testing.T) {
	t.Run("Concurrent changes to other fields are preserved", func(t *testing.T) {
		// The spec as read at the start of the update cycle
		original := helmApp("1.0.0")

		// Meanwhile, another client changes unrelated fields
		live := helmApp("1.0.0")
		live.Spec.Destination.Namespace = "new-ns"
		newLimit := int64(42)
		live.Spec.RevisionHistoryLimit = &newLimit
		live.Spec.SyncPolicy = &v1alpha1.SyncPolicy{SyncOptions: v1alpha1.SyncOptions{"CreateNamespace=true"}}

		fakeClient, err := newTestK8sClient(live)
		require.NoError(t, err)

		// Image Updater sets the new tag on its copy of the original
		updated := original.Spec.DeepCopy()
		updated.Source.Helm.Parameters[1].Value = "1.0.1"

		_, err = fakeClient.UpdateSpec(context.Background(), updateSpecRequest(updated), &original.Spec)
		require.NoError(t, err)

		got, err := fakeClient.GetApplication(context.Background(), "testns", "test-app")
		require.NoError(t, err)
		assert.Equal(t, []v1alpha1.HelmParameter{{Name: "image.name", Value: "nginx"}, {Name: "image.tag", Value: "1.0.1"}}, got.Spec.Source.Helm.Parameters)
		assert.Equal(t, "new-ns", got.Spec.Destination.Namespace)
		assert.Equal(t, "https://kubernetes.default.svc", got.Spec.Destination.Server)
		require.NotNil(t, got.Spec.RevisionHistoryLimit)
		assert.Equal(t, int64(42), *got.Spec.RevisionHistoryLimit)
		require.NotNil(t, got.Spec.SyncPolicy)
		assert.Equal(t, v1alpha1.SyncOptions{"CreateNamespace=true"}, got.Spec.SyncPolicy.SyncOptions)
		assert.Equal(t, "default", got.Spec.Project)
		assert.Equal(t, "https://github.com/example/repo", got.Spec.Source.RepoURL)
	})

	t.Run("Unchanged values inside replaced sources are kept exactly", func(t *testing.T) {
		// An image change in a multi-source application replaces the whole
		// sources array. Explicit nulls and large numbers in the untouched
		// valuesObject must be written back as they were.
		valuesObject := `{"feature":null,"id":9007199254740993,"list":[{"a":null}]}`
		multiSourceApp := func(tag string) *v1alpha1.Application {
			app := helmApp(tag)
			src := *app.Spec.Source
			src.Helm.ValuesObject = &runtime.RawExtension{Raw: []byte(valuesObject)}
			app.Spec.Source = nil
			app.Spec.Sources = v1alpha1.ApplicationSources{src, {RepoURL: "https://github.com/example/values", Ref: "values"}}
			return app
		}
		original := multiSourceApp("1.0.0")
		fakeClient, err := newTestK8sClient(multiSourceApp("1.0.0"))
		require.NoError(t, err)

		updated := original.Spec.DeepCopy()
		updated.Sources[0].Helm.Parameters[1].Value = "1.0.1"

		_, err = fakeClient.UpdateSpec(context.Background(), updateSpecRequest(updated), &original.Spec)
		require.NoError(t, err)

		got, err := fakeClient.GetApplication(context.Background(), "testns", "test-app")
		require.NoError(t, err)
		require.Len(t, got.Spec.Sources, 2)
		assert.Equal(t, "1.0.1", got.Spec.Sources[0].Helm.Parameters[1].Value)
		require.NotNil(t, got.Spec.Sources[0].Helm.ValuesObject)
		assert.JSONEq(t, valuesObject, string(got.Spec.Sources[0].Helm.ValuesObject.Raw))
	})

	t.Run("Concurrent change to the same field is not overwritten", func(t *testing.T) {
		original := helmApp("1.0.0")
		// Another client changed the Helm parameters in the meantime
		live := helmApp("1.0.0")
		live.Spec.Source.Helm.Parameters = append(live.Spec.Source.Helm.Parameters, v1alpha1.HelmParameter{Name: "replicas", Value: "3"})

		fakeClient, err := newTestK8sClient(live)
		require.NoError(t, err)
		errorClient := &errorSimulatingClient{ArgoCDK8sClient: *fakeClient, updateError: fmt.Errorf("update must not be called")}

		updated := original.Spec.DeepCopy()
		updated.Source.Helm.Parameters[1].Value = "1.0.1"

		_, err = errorClient.UpdateSpec(context.Background(), updateSpecRequest(updated), &original.Spec)
		require.ErrorIs(t, err, ErrConcurrentSpecChange)
		assert.Contains(t, err.Error(), "spec.source.helm.parameters")

		got, err := fakeClient.GetApplication(context.Background(), "testns", "test-app")
		require.NoError(t, err)
		assert.Equal(t, live.Spec.Source.Helm.Parameters, got.Spec.Source.Helm.Parameters)
	})

	t.Run("Identical concurrent change to the same field is not a conflict", func(t *testing.T) {
		original := helmApp("1.0.0")
		live := helmApp("1.0.1")
		live.Spec.Destination.Namespace = "new-ns"

		fakeClient, err := newTestK8sClient(live)
		require.NoError(t, err)

		updated := original.Spec.DeepCopy()
		updated.Source.Helm.Parameters[1].Value = "1.0.1"

		_, err = fakeClient.UpdateSpec(context.Background(), updateSpecRequest(updated), &original.Spec)
		require.NoError(t, err)

		got, err := fakeClient.GetApplication(context.Background(), "testns", "test-app")
		require.NoError(t, err)
		assert.Equal(t, "1.0.1", got.Spec.Source.Helm.Parameters[1].Value)
		assert.Equal(t, "new-ns", got.Spec.Destination.Namespace)
	})

	t.Run("Changes are rebased onto the re-fetched application after a conflict", func(t *testing.T) {
		original := helmApp("1.0.0")
		fakeClient, err := newTestK8sClient(helmApp("1.0.0"))
		require.NoError(t, err)

		c := &concurrentWriteClient{
			ArgoCDK8sClient: *fakeClient,
			mutate: func(app *v1alpha1.Application) {
				app.Spec.Destination.Namespace = "new-ns"
			},
		}

		updated := original.Spec.DeepCopy()
		updated.Source.Helm.Parameters[1].Value = "1.0.1"

		_, err = updateApplicationSpec(context.Background(), c, updateSpecRequest(updated), &original.Spec)
		require.NoError(t, err)
		assert.Equal(t, 2, c.updates)

		got, err := fakeClient.GetApplication(context.Background(), "testns", "test-app")
		require.NoError(t, err)
		assert.Equal(t, "1.0.1", got.Spec.Source.Helm.Parameters[1].Value)
		assert.Equal(t, "new-ns", got.Spec.Destination.Namespace)
	})

	t.Run("Conflicting change made between retries is detected", func(t *testing.T) {
		original := helmApp("1.0.0")
		fakeClient, err := newTestK8sClient(helmApp("1.0.0"))
		require.NoError(t, err)

		c := &concurrentWriteClient{
			ArgoCDK8sClient: *fakeClient,
			mutate: func(app *v1alpha1.Application) {
				app.Spec.Source.Helm.Parameters[1].Value = "2.0.0"
			},
		}

		updated := original.Spec.DeepCopy()
		updated.Source.Helm.Parameters[1].Value = "1.0.1"

		_, err = updateApplicationSpec(context.Background(), c, updateSpecRequest(updated), &original.Spec)
		require.ErrorIs(t, err, ErrConcurrentSpecChange)
		assert.Equal(t, 1, c.updates)

		got, err := fakeClient.GetApplication(context.Background(), "testns", "test-app")
		require.NoError(t, err)
		assert.Equal(t, "2.0.0", got.Spec.Source.Helm.Parameters[1].Value)
	})

	t.Run("No changes does not write the application", func(t *testing.T) {
		original := helmApp("1.0.0")
		fakeClient, err := newTestK8sClient(helmApp("1.0.0"))
		require.NoError(t, err)
		errorClient := &errorSimulatingClient{ArgoCDK8sClient: *fakeClient, updateError: fmt.Errorf("update must not be called")}

		_, err = errorClient.UpdateSpec(context.Background(), updateSpecRequest(original.Spec.DeepCopy()), &original.Spec)
		require.NoError(t, err)
	})

	t.Run("Kustomize images and newly created fields are applied", func(t *testing.T) {
		original := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				Destination: v1alpha1.ApplicationDestination{Namespace: "old-ns"},
				Source:      &v1alpha1.ApplicationSource{RepoURL: "https://github.com/example/repo"},
			},
		}
		live := original.DeepCopy()
		live.Spec.Destination.Namespace = "new-ns"
		fakeClient, err := newTestK8sClient(live)
		require.NoError(t, err)

		updated := original.Spec.DeepCopy()
		updated.Source.Kustomize = &v1alpha1.ApplicationSourceKustomize{Images: v1alpha1.KustomizeImages{"nginx:1.0.1"}}

		_, err = fakeClient.UpdateSpec(context.Background(), updateSpecRequest(updated), &original.Spec)
		require.NoError(t, err)

		got, err := fakeClient.GetApplication(context.Background(), "testns", "test-app")
		require.NoError(t, err)
		require.NotNil(t, got.Spec.Source.Kustomize)
		assert.Equal(t, v1alpha1.KustomizeImages{"nginx:1.0.1"}, got.Spec.Source.Kustomize.Images)
		assert.Equal(t, "new-ns", got.Spec.Destination.Namespace)
	})

	t.Run("Multi-source: concurrent change to another source conflicts", func(t *testing.T) {
		// A merge patch replaces arrays as a whole, so a change anywhere in
		// spec.sources must not be overwritten with the stale array.
		original := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					{RepoURL: "https://github.com/example/chart", Helm: &v1alpha1.ApplicationSourceHelm{Parameters: []v1alpha1.HelmParameter{{Name: "image.tag", Value: "1.0.0"}}}},
					{RepoURL: "https://github.com/example/values", TargetRevision: "v1", Ref: "values"},
				},
			},
		}
		live := original.DeepCopy()
		live.Spec.Sources[1].TargetRevision = "v2"
		fakeClient, err := newTestK8sClient(live)
		require.NoError(t, err)

		updated := original.Spec.DeepCopy()
		updated.Sources[0].Helm.Parameters[0].Value = "1.0.1"

		_, err = fakeClient.UpdateSpec(context.Background(), updateSpecRequest(updated), &original.Spec)
		require.ErrorIs(t, err, ErrConcurrentSpecChange)

		got, err := fakeClient.GetApplication(context.Background(), "testns", "test-app")
		require.NoError(t, err)
		assert.Equal(t, "v2", got.Spec.Sources[1].TargetRevision)
		assert.Equal(t, "1.0.0", got.Spec.Sources[0].Helm.Parameters[0].Value)
	})

	t.Run("Multi-source: update without concurrent changes", func(t *testing.T) {
		original := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					{RepoURL: "https://github.com/example/chart", Helm: &v1alpha1.ApplicationSourceHelm{Parameters: []v1alpha1.HelmParameter{{Name: "image.tag", Value: "1.0.0"}}}},
					{RepoURL: "https://github.com/example/values", TargetRevision: "v1", Ref: "values"},
				},
			},
		}
		fakeClient, err := newTestK8sClient(original.DeepCopy())
		require.NoError(t, err)

		updated := original.Spec.DeepCopy()
		updated.Sources[0].Helm.Parameters[0].Value = "1.0.1"

		_, err = fakeClient.UpdateSpec(context.Background(), updateSpecRequest(updated), &original.Spec)
		require.NoError(t, err)

		got, err := fakeClient.GetApplication(context.Background(), "testns", "test-app")
		require.NoError(t, err)
		assert.Equal(t, *updated, got.Spec)
	})

	t.Run("Nil spec is rejected", func(t *testing.T) {
		fakeClient, err := newTestK8sClient(helmApp("1.0.0"))
		require.NoError(t, err)
		_, err = fakeClient.UpdateSpec(context.Background(), updateSpecRequest(nil), nil)
		require.Error(t, err)
	})
}

func Test_mergePatchesConflict(t *testing.T) {
	tests := []struct {
		name     string
		ours     map[string]any
		theirs   map[string]any
		conflict bool
		path     string
	}{
		{name: "disjoint fields", ours: map[string]any{"a": 1}, theirs: map[string]any{"b": 2}},
		{name: "disjoint nested fields", ours: map[string]any{"a": map[string]any{"x": 1}}, theirs: map[string]any{"a": map[string]any{"y": 2}}},
		{name: "same field different value", ours: map[string]any{"a": map[string]any{"x": 1}}, theirs: map[string]any{"a": map[string]any{"x": 2}}, conflict: true, path: "spec.a.x"},
		{name: "same field same value", ours: map[string]any{"a": []any{"v"}}, theirs: map[string]any{"a": []any{"v"}}},
		{name: "they removed the parent object", ours: map[string]any{"a": map[string]any{"x": 1}}, theirs: map[string]any{"a": nil}, conflict: true, path: "spec.a"},
		{name: "they replaced the array we change", ours: map[string]any{"a": []any{"1"}}, theirs: map[string]any{"a": []any{"2"}}, conflict: true, path: "spec.a"},
		{name: "no concurrent changes", ours: map[string]any{"a": 1}, theirs: map[string]any{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, conflict := mergePatchesConflict(tt.ours, tt.theirs, "spec")
			assert.Equal(t, tt.conflict, conflict)
			assert.Equal(t, tt.path, path)
		})
	}
}

// conflictSimulatingClient is a test client that simulates conflicts during updates
type conflictSimulatingClient struct {
	ArgoCDK8sClient
	attempts     int
	maxConflicts int
}

func (c *conflictSimulatingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	c.attempts++
	if c.attempts <= c.maxConflicts {
		return errors.NewConflict(
			v1alpha1.Resource("applications"),
			obj.GetName(),
			fmt.Errorf("conflict updating %s", obj.GetName()),
		)
	}
	return c.ArgoCDK8sClient.Update(ctx, obj, opts...)
}

// UpdateSpec runs the real implementation against this client, so that the
// overridden Update method is used.
func (c *conflictSimulatingClient) UpdateSpec(ctx context.Context, spec *application.ApplicationUpdateSpecRequest, original *v1alpha1.ApplicationSpec) (*v1alpha1.ApplicationSpec, error) {
	return updateApplicationSpec(ctx, c, spec, original)
}

// errorSimulatingClient is a test client that returns a specific error during updates
type errorSimulatingClient struct {
	ArgoCDK8sClient
	updateError error
}

func (e *errorSimulatingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	return e.updateError
}

// UpdateSpec runs the real implementation against this client, so that the
// overridden Update method is used.
func (e *errorSimulatingClient) UpdateSpec(ctx context.Context, spec *application.ApplicationUpdateSpecRequest, original *v1alpha1.ApplicationSpec) (*v1alpha1.ApplicationSpec, error) {
	return updateApplicationSpec(ctx, e, spec, original)
}

func Test_parseImageList(t *testing.T) {
	// newExpectedImageForIuCR is a helper to construct an expected image object.
	newExpectedImageForIuCR := func(identifier string, kustomizeName string) *Image {
		// First, create the neutral image identity. This call correctly
		// sets the `original` field on the returned object.
		imgIdentity := image.NewFromIdentifier(identifier)

		// Then, create the application-specific image, embedding the identity.
		// By assigning the whole identity struct, we ensure the `original`
		// field is preserved in our expected object.
		img := &Image{
			ContainerImage:     imgIdentity, // This is the crucial fix
			UpdateStrategy:     image.StrategySemVer,
			ForceUpdate:        false,
			AllowTags:          "",
			PullSecret:         "",
			IgnoreTags:         []string{},
			Platforms:          []string{},
			HelmSourceIndex:    -1,
			HelmImageName:      "",
			HelmImageTag:       "",
			HelmImageSpec:      "",
			KustomizeImageName: kustomizeName,
		}

		if kustomizeName != "" {
			img.KustomizeImage = image.NewFromIdentifier(kustomizeName)
		}

		return img
	}

	testCases := []struct {
		name           string
		inputImages    []api.ImageConfig
		expectedImages ImageList
	}{
		{
			name: "Basic parsing with alias",
			inputImages: []api.ImageConfig{
				{Alias: "web", ImageName: "nginx:1.21.0"},
				{Alias: "db", ImageName: "postgres:14"},
			},
			expectedImages: ImageList{
				newExpectedImageForIuCR("web=nginx:1.21.0", ""),
				newExpectedImageForIuCR("db=postgres:14", ""),
			},
		},
		{
			name: "Parsing with Kustomize override",
			inputImages: []api.ImageConfig{
				{
					Alias:     "web",
					ImageName: "nginx:1.21.0",
					ManifestTarget: &api.ManifestTarget{
						Kustomize: &api.KustomizeTarget{
							Name: new("my-custom-nginx-name"),
						},
					},
				},
			},
			expectedImages: ImageList{
				newExpectedImageForIuCR("web=nginx:1.21.0", "my-custom-nginx-name"),
			},
		},
		{
			name: "Mixed list with and without Kustomize override",
			inputImages: []api.ImageConfig{
				{
					Alias:     "web",
					ImageName: "nginx:1.21.0",
					ManifestTarget: &api.ManifestTarget{
						Kustomize: &api.KustomizeTarget{
							Name: new("my-custom-nginx-name"),
						},
					},
				},
				{Alias: "db", ImageName: "postgres:14"},
			},
			expectedImages: ImageList{
				newExpectedImageForIuCR("web=nginx:1.21.0", "my-custom-nginx-name"),
				newExpectedImageForIuCR("db=postgres:14", ""),
			},
		},
		{
			name:           "Empty input slice",
			inputImages:    []api.ImageConfig{},
			expectedImages: ImageList{},
		},
		{
			name:           "Nil input slice",
			inputImages:    nil,
			expectedImages: ImageList{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseImageList(context.Background(), nil, "", tc.inputImages, nil, nil, nil)
			require.NotNil(t, got)
			assert.ElementsMatch(t, tc.expectedImages, *got, "The parsed image list should match the expected list")
		})
	}

	// Webhook filtering behavior
	t.Run("Webhook: match by repository with empty registry", func(t *testing.T) {
		images := []api.ImageConfig{{Alias: "web", ImageName: "nginx:1.21.0"}}
		event := &WebhookEvent{RegistryURL: "ghcr.io", Repository: "nginx"}
		got := parseImageList(context.Background(), nil, "", images, nil, nil, event)
		require.NotNil(t, got)
		expected := ImageList{newExpectedImageForIuCR("web=nginx:1.21.0", "")}
		assert.ElementsMatch(t, expected, *got)
	})

	t.Run("Webhook: skip on repository mismatch", func(t *testing.T) {
		images := []api.ImageConfig{{Alias: "web", ImageName: "nginx:1.21.0"}}
		event := &WebhookEvent{RegistryURL: "ghcr.io", Repository: "redis"}
		got := parseImageList(context.Background(), nil, "", images, nil, nil, event)
		require.NotNil(t, got)
		assert.Len(t, *got, 0)
	})

	t.Run("Webhook: skip on registry mismatch", func(t *testing.T) {
		images := []api.ImageConfig{{Alias: "idp", ImageName: "quay.io/dexidp/dex:v1.23.0"}}
		event := &WebhookEvent{RegistryURL: "ghcr.io", Repository: "dexidp/dex"}
		got := parseImageList(context.Background(), nil, "", images, nil, nil, event)
		require.NotNil(t, got)
		assert.Len(t, *got, 0)
	})

	t.Run("Webhook: match with explicit registry and repository", func(t *testing.T) {
		images := []api.ImageConfig{{Alias: "app", ImageName: "ghcr.io/myorg/app:1.0"}}
		event := &WebhookEvent{RegistryURL: "ghcr.io", Repository: "myorg/app"}
		got := parseImageList(context.Background(), nil, "", images, nil, nil, event)
		require.NotNil(t, got)
		expected := ImageList{newExpectedImageForIuCR("app=ghcr.io/myorg/app:1.0", "")}
		assert.ElementsMatch(t, expected, *got)
	})

	t.Run("Webhook: multiple images only matching kept", func(t *testing.T) {
		images := []api.ImageConfig{
			{Alias: "web", ImageName: "nginx:1.21.0"},
			{Alias: "db", ImageName: "redis:6"},
			{Alias: "app", ImageName: "ghcr.io/myorg/app:2.0"},
		}
		event := &WebhookEvent{RegistryURL: "ghcr.io", Repository: "myorg/app"}
		got := parseImageList(context.Background(), nil, "", images, nil, nil, event)
		require.NotNil(t, got)
		expected := ImageList{newExpectedImageForIuCR("app=ghcr.io/myorg/app:2.0", "")}
		assert.ElementsMatch(t, expected, *got)
	})

	// The calver strategy reads the tag position of the image name as the
	// layout of the tags in the registry, so the whole layout has to survive
	// being parsed as an image reference, and a layout that cannot work has to
	// be caught here rather than once per cycle against the registry.
	t.Run("CalVer: the layout survives the image reference", func(t *testing.T) {
		layouts := []string{
			"vYYYY-0M-0D",
			"vYYYY-0M-0D-MICRO",
			"vYY.MINOR.MICRO-MODIFIER",
			"release-YYYY_0M_0D",
			"YYYY0M0D",
			"MAJOR.YY.0M",
		}
		for _, layout := range layouts {
			t.Run(layout, func(t *testing.T) {
				images := []api.ImageConfig{{
					Alias:                "app",
					ImageName:            "ghcr.io/myorg/app:" + layout,
					CommonUpdateSettings: &api.CommonUpdateSettings{UpdateStrategy: new(image.StrategyCalVer.String())},
				}}
				got := parseImageList(context.Background(), nil, "", images, nil, nil, nil)
				require.NotNil(t, got)
				require.Len(t, *got, 1, "layout %s did not survive the image reference", layout)

				img := (*got)[0]
				assert.Equal(t, image.StrategyCalVer, img.UpdateStrategy)
				require.NotNil(t, img.ImageTag)
				assert.Equal(t, layout, img.ImageTag.TagName, "the layout must reach the updater unchanged")
			})
		}
	})

	t.Run("CalVer: an image with no tag falls back to the default layout", func(t *testing.T) {
		images := []api.ImageConfig{{
			Alias:                "app",
			ImageName:            "ghcr.io/myorg/app",
			CommonUpdateSettings: &api.CommonUpdateSettings{UpdateStrategy: new(image.StrategyCalVer.String())},
		}}
		got := parseImageList(context.Background(), nil, "", images, nil, nil, nil)
		require.NotNil(t, got)
		require.Len(t, *got, 1)
		assert.Nil(t, (*got)[0].ImageTag)
	})

	t.Run("CalVer: an unusable layout is rejected when the config is read", func(t *testing.T) {
		// A concrete tag in the layout position is the mistake this strategy
		// invites, and it must not cost a registry round-trip per cycle.
		for _, badLayout := range []string{"v2026-01-30", "vYYYY-0M-D", "v0M-0D"} {
			t.Run(badLayout, func(t *testing.T) {
				images := []api.ImageConfig{{
					Alias:                "app",
					ImageName:            "ghcr.io/myorg/app:" + badLayout,
					CommonUpdateSettings: &api.CommonUpdateSettings{UpdateStrategy: new(image.StrategyCalVer.String())},
				}}
				got := parseImageList(context.Background(), nil, "", images, nil, nil, nil)
				require.NotNil(t, got)
				assert.Len(t, *got, 0, "layout %s should have been rejected", badLayout)
			})
		}
	})

	t.Run("Other strategies keep accepting a concrete tag", func(t *testing.T) {
		// The layout check is specific to calver and must not reject the
		// version constraints every other strategy puts in that position.
		for _, strategy := range []image.UpdateStrategy{image.StrategySemVer, image.StrategyDigest, image.StrategyNewestBuild, image.StrategyAlphabetical} {
			t.Run(strategy.String(), func(t *testing.T) {
				images := []api.ImageConfig{{
					Alias:                "app",
					ImageName:            "ghcr.io/myorg/app:1.2.x",
					CommonUpdateSettings: &api.CommonUpdateSettings{UpdateStrategy: new(strategy.String())},
				}}
				got := parseImageList(context.Background(), nil, "", images, nil, nil, nil)
				require.NotNil(t, got)
				assert.Len(t, *got, 1)
			})
		}
	})

	// Image signature verification behavior
	makeVerifyKubeClient := func(secrets ...runtime.Object) *kube.ImageUpdaterKubernetesClient {
		clientset := fake.NewFakeClientsetWithResources(secrets...)
		return &kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: clientset,
				Context:   context.Background(),
			},
		}
	}

	t.Run("Verification: image proceeds normally when no imagesVerification configured at any level", func(t *testing.T) {
		// No appImagesVerification, no image-level ImagesVerification →
		// mergeImagesVerification(nil, nil) returns nil → newImageFromImagesVerification
		// exits early → EnableVerification=false → image is included normally.
		images := []api.ImageConfig{
			{Alias: "web", ImageName: "nginx:1.21.0"},
		}
		got := parseImageList(context.Background(), makeVerifyKubeClient(), "argocd", images, nil, nil, nil)
		require.NotNil(t, got)
		assert.Len(t, *got, 1, "image with no verification config should proceed without verification")
	})

	t.Run("Verification: image included when enabled=false opts out", func(t *testing.T) {
		// Image-level enabled=false → early return from newImageFromCommonImagesVerification,
		// no error → image is kept in the list
		images := []api.ImageConfig{
			{
				Alias:     "nginx",
				ImageName: "nginx:1.21.0",
				ImagesVerification: &api.ImagesVerification{
					Enabled: new(false),
				},
			},
		}
		got := parseImageList(context.Background(), makeVerifyKubeClient(), "argocd", images, nil, nil, nil)
		require.NotNil(t, got)
		assert.Len(t, *got, 1)
		assert.False(t, (*got)[0].EnableVerification)
	})

	t.Run("Verification: image included with Verify populated when valid cosign-key config", func(t *testing.T) {
		const fakePEM = "-----BEGIN PUBLIC KEY-----\nfake\n-----END PUBLIC KEY-----"
		secret := &v1core.Secret{
			ObjectMeta: v1.ObjectMeta{Namespace: "argocd", Name: "org-key"},
			Data:       map[string][]byte{"cosign.pub": []byte(fakePEM)},
		}
		images := []api.ImageConfig{
			{Alias: "app", ImageName: "ghcr.io/org/app:1.0"},
		}
		appVerification := &api.ImagesVerification{

			CosignKey: &api.SecretRef{SecretName: "org-key", Key: "cosign.pub"},
		}
		got := parseImageList(context.Background(), makeVerifyKubeClient(secret), "argocd", images, nil, appVerification, nil)
		require.NotNil(t, got)
		require.Len(t, *got, 1)
		img := (*got)[0]
		assert.True(t, img.EnableVerification)
		require.NotNil(t, img.Verify)
		assert.Equal(t, fakePEM, img.Verify.CosignKey)
	})

	t.Run("Verification: image skipped when secret does not exist in kube", func(t *testing.T) {
		images := []api.ImageConfig{
			{Alias: "app", ImageName: "ghcr.io/org/app:1.0"},
		}
		appVerification := &api.ImagesVerification{

			CosignKey: &api.SecretRef{SecretName: "nonexistent-secret", Key: "cosign.pub"},
		}
		got := parseImageList(context.Background(), makeVerifyKubeClient(), "argocd", images, nil, appVerification, nil)
		require.NotNil(t, got)
		assert.Len(t, *got, 0, "image should be skipped when secret lookup fails")
	})

	t.Run("Verification: mixed list — verified image has Verify populated, unverified image proceeds normally", func(t *testing.T) {
		const fakePEM = "-----BEGIN PUBLIC KEY-----\nfake\n-----END PUBLIC KEY-----"
		secret := &v1core.Secret{
			ObjectMeta: v1.ObjectMeta{Namespace: "argocd", Name: "org-key"},
			Data:       map[string][]byte{"cosign.pub": []byte(fakePEM)},
		}
		images := []api.ImageConfig{
			{
				// image-level imagesVerification configured — included with Verify populated
				Alias:     "app",
				ImageName: "ghcr.io/org/app:1.0",
				ImagesVerification: &api.ImagesVerification{
					CosignKey: &api.SecretRef{SecretName: "org-key", Key: "cosign.pub"},
				},
			},
			{
				// no imagesVerification at any level — included without verification
				Alias:     "nginx",
				ImageName: "nginx:1.21.0",
			},
		}
		got := parseImageList(context.Background(), makeVerifyKubeClient(secret), "argocd", images, nil, nil, nil)
		require.NotNil(t, got)
		require.Len(t, *got, 2)

		// find each image by alias regardless of order
		var appImg, nginxImg *Image
		for i := range *got {
			switch (*got)[i].ImageAlias {
			case "app":
				appImg = (*got)[i]
			case "nginx":
				nginxImg = (*got)[i]
			}
		}
		require.NotNil(t, appImg, "app image should be included")
		assert.True(t, appImg.EnableVerification)
		assert.NotNil(t, appImg.Verify)

		require.NotNil(t, nginxImg, "nginx image should be included without verification")
		assert.False(t, nginxImg.EnableVerification)
		assert.Nil(t, nginxImg.Verify)
	})
}

// Assisted-by: Gemini AI
func Test_mergeCommonUpdateSettings(t *testing.T) {
	t.Run("should return empty settings when all inputs are nil", func(t *testing.T) {
		merged := mergeCommonUpdateSettings(nil, nil)
		assert.Equal(t, &api.CommonUpdateSettings{}, merged)
	})

	t.Run("should use global settings when app settings are nil", func(t *testing.T) {
		global := &api.CommonUpdateSettings{
			UpdateStrategy: new("semver"),
		}
		merged := mergeCommonUpdateSettings(global, nil)
		assert.Equal(t, global, merged)
	})

	t.Run("should use app settings when global settings are nil", func(t *testing.T) {
		app := &api.CommonUpdateSettings{
			UpdateStrategy: new("latest"),
		}
		merged := mergeCommonUpdateSettings(nil, app)
		assert.Equal(t, app, merged)
	})

	t.Run("should override global settings with app settings", func(t *testing.T) {
		global := &api.CommonUpdateSettings{
			UpdateStrategy: new("semver"),
			AllowTags:      new("v1.*"),
		}
		app := &api.CommonUpdateSettings{
			UpdateStrategy: new("latest"),
		}
		merged := mergeCommonUpdateSettings(global, app)
		assert.Equal(t, "latest", *merged.UpdateStrategy)
		assert.Equal(t, "v1.*", *merged.AllowTags)
	})

	t.Run("should merge settings, taking non-nil fields from each level", func(t *testing.T) {
		global := &api.CommonUpdateSettings{
			UpdateStrategy: new("semver"),
			ForceUpdate:    new(false),
		}
		app := &api.CommonUpdateSettings{
			ForceUpdate: new(true),
			AllowTags:   new("v1.*"),
		}
		imageSettings := &api.CommonUpdateSettings{
			AllowTags: new("rc-*"),
		}
		merged := mergeCommonUpdateSettings(global, app, imageSettings)
		assert.Equal(t, "semver", *merged.UpdateStrategy)
		assert.True(t, *merged.ForceUpdate)
		assert.Equal(t, "rc-*", *merged.AllowTags)
	})
}

func Test_mergeImagesVerification(t *testing.T) {
	secretRef := func(name, key string) *api.SecretRef {
		return &api.SecretRef{SecretName: name, Key: key}
	}

	t.Run("all nil inputs returns nil (no imagesVerification block present at any scope)", func(t *testing.T) {
		// nil return lets newImageFromImagesVerification exit early so the image
		// proceeds without verification — same behaviour as before the feature.
		merged := mergeImagesVerification(nil, nil)
		assert.Nil(t, merged)
	})

	t.Run("single nil input returns nil", func(t *testing.T) {
		merged := mergeImagesVerification(nil)
		assert.Nil(t, merged)
	})

	t.Run("global settings propagate when app level is nil", func(t *testing.T) {
		global := &api.ImagesVerification{

			Enabled:   new(true),
			CosignKey: secretRef("org-key", "cosign.pub"),
		}
		merged := mergeImagesVerification(global, nil)
		assert.True(t, *merged.Enabled)
		assert.Equal(t, "org-key", merged.CosignKey.SecretName)
	})

	t.Run("image level overrides global cosignKey", func(t *testing.T) {
		global := &api.ImagesVerification{

			Enabled:   new(true),
			CosignKey: secretRef("org-key", "cosign.pub"),
		}
		imageLevel := &api.ImagesVerification{

			CosignKey: secretRef("image-key", "cosign.pub"),
		}
		merged := mergeImagesVerification(global, imageLevel)

		assert.True(t, *merged.Enabled)
		assert.Equal(t, "image-key", merged.CosignKey.SecretName)
	})

	t.Run("image level enabled=false opts out while inheriting global key", func(t *testing.T) {
		global := &api.ImagesVerification{

			Enabled:   new(true),
			CosignKey: secretRef("org-key", "cosign.pub"),
		}
		imageLevel := &api.ImagesVerification{
			Enabled: new(false),
		}
		merged := mergeImagesVerification(global, imageLevel)
		assert.False(t, *merged.Enabled)
		// cosignKey is inherited from global
		assert.Equal(t, "org-key", merged.CosignKey.SecretName)
	})

	t.Run("image level nil Enable does not override global Enable=false", func(t *testing.T) {
		global := &api.ImagesVerification{
			Enabled: new(false),
		}
		imageLevel := &api.ImagesVerification{
			CosignKey: secretRef("image-key", "cosign.pub"),
		}
		merged := mergeImagesVerification(global, imageLevel)
		assert.False(t, *merged.Enabled)
		assert.Equal(t, "image-key", merged.CosignKey.SecretName)
	})

	t.Run("three-level merge: image level wins over app over global", func(t *testing.T) {
		global := &api.ImagesVerification{

			Enabled:   new(true),
			CosignKey: secretRef("global-key", "cosign.pub"),
		}
		appLevel := &api.ImagesVerification{
			CosignKey: secretRef("app-key", "cosign.pub"),
		}
		imageLevel := &api.ImagesVerification{
			CosignKey: secretRef("image-key", "cosign.pub"),
		}
		merged := mergeImagesVerification(global, appLevel, imageLevel)

		assert.True(t, *merged.Enabled)
		assert.Equal(t, "image-key", merged.CosignKey.SecretName)
	})

	t.Run("empty non-nil struct does not overwrite previously merged values", func(t *testing.T) {
		global := &api.ImagesVerification{

			Enabled:   new(true),
			CosignKey: secretRef("org-key", "cosign.pub"),
		}
		empty := &api.ImagesVerification{}
		merged := mergeImagesVerification(global, empty)

		assert.True(t, *merged.Enabled)
		assert.Equal(t, "org-key", merged.CosignKey.SecretName)
	})
}

func Test_newImageFromImagesVerification(t *testing.T) {
	const (
		testNamespace = "argocd"
		secretName    = "org-cosign-key"
		secretKey     = "cosign.pub"
		fakePEM       = "-----BEGIN PUBLIC KEY-----\nfakepemcontent\n-----END PUBLIC KEY-----"
	)

	makeKubeClient := func(secrets ...runtime.Object) *kube.ImageUpdaterKubernetesClient {
		clientset := fake.NewFakeClientsetWithResources(secrets...)
		return &kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: clientset,
				Context:   context.Background(),
			},
		}
	}

	makeSecret := func(ns, name, key, value string) runtime.Object {
		return &v1core.Secret{
			ObjectMeta: v1.ObjectMeta{Namespace: ns, Name: name},
			Data:       map[string][]byte{key: []byte(value)},
		}
	}

	baseImg := func() *Image {
		return &Image{ContainerImage: &image.ContainerImage{}}
	}

	t.Run("nil settings returns img unchanged", func(t *testing.T) {
		img := baseImg()
		result, err := newImageFromImagesVerification(makeKubeClient(), testNamespace, nil, img)
		require.NoError(t, err)
		assert.Same(t, img, result)
		assert.False(t, result.EnableVerification)
		assert.Nil(t, result.Verify)
	})

	t.Run("enabled=false opts out without requiring method or secret", func(t *testing.T) {
		img := baseImg()
		settings := &api.ImagesVerification{Enabled: new(false)}
		result, err := newImageFromImagesVerification(makeKubeClient(), testNamespace, settings, img)
		require.NoError(t, err)
		assert.False(t, result.EnableVerification)
		assert.Nil(t, result.Verify)
	})

	t.Run("enabled=true without cosignKey returns error", func(t *testing.T) {
		img := baseImg()
		settings := &api.ImagesVerification{
			Enabled: new(true),
		}
		_, err := newImageFromImagesVerification(makeKubeClient(), testNamespace, settings, img)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cosignKey is required when verification is enabled")
	})

	t.Run("cosign-key with secret not found in kube returns error", func(t *testing.T) {
		img := baseImg()
		settings := &api.ImagesVerification{

			CosignKey: &api.SecretRef{SecretName: "nonexistent", Key: secretKey},
		}
		_, err := newImageFromImagesVerification(makeKubeClient(), testNamespace, settings, img)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to fetch public key secret field")
	})

	t.Run("cosign-key with valid secret populates Verify correctly", func(t *testing.T) {
		secret := makeSecret(testNamespace, secretName, secretKey, fakePEM)
		img := baseImg()
		settings := &api.ImagesVerification{

			CosignKey: &api.SecretRef{SecretName: secretName, Key: secretKey},
		}
		result, err := newImageFromImagesVerification(makeKubeClient(secret), testNamespace, settings, img)
		require.NoError(t, err)
		assert.True(t, result.EnableVerification)
		require.NotNil(t, result.Verify)
		assert.Equal(t, fakePEM, result.Verify.CosignKey)
	})

	t.Run("nil img.Verify is initialised before use — no panic", func(t *testing.T) {
		secret := makeSecret(testNamespace, secretName, secretKey, fakePEM)
		img := baseImg()
		assert.Nil(t, img.Verify)
		settings := &api.ImagesVerification{

			CosignKey: &api.SecretRef{SecretName: secretName, Key: secretKey},
		}
		result, err := newImageFromImagesVerification(makeKubeClient(secret), testNamespace, settings, img)
		require.NoError(t, err)
		require.NotNil(t, result.Verify)
	})

}

func Test_newImageFromSettings(t *testing.T) {
	t.Run("should return default settings when settings are nil", func(t *testing.T) {
		// Expected: A new image with the hardcoded default values.
		img := newImageFromCommonUpdateSettings(context.Background(), nil)

		assert.NotNil(t, img)
		assert.Equal(t, image.StrategySemVer, img.UpdateStrategy)
		assert.False(t, img.ForceUpdate)
		assert.Equal(t, "", img.AllowTags)
		assert.Equal(t, "", img.PullSecret)
		assert.Equal(t, []string{}, img.IgnoreTags, "IgnoreTags should be an empty, non-nil slice")
	})

	t.Run("should apply settings on top of defaults", func(t *testing.T) {
		// Expected: The defaults are overridden by the provided settings.
		settings := &api.CommonUpdateSettings{
			UpdateStrategy: new(image.StrategyNewestBuild.String()),
			ForceUpdate:    new(true),
			AllowTags:      new("v1.*"),
			PullSecret:     new("my-secret"),
			IgnoreTags:     []string{"v1.0.0"},
		}

		img := newImageFromCommonUpdateSettings(context.Background(), settings)

		assert.NotNil(t, img)
		assert.Equal(t, image.StrategyNewestBuild, img.UpdateStrategy)
		assert.True(t, img.ForceUpdate)
		assert.Equal(t, "v1.*", img.AllowTags)
		assert.Equal(t, "my-secret", img.PullSecret)
		assert.Equal(t, []string{"v1.0.0"}, img.IgnoreTags)
	})

	t.Run("should handle empty but non-nil settings struct", func(t *testing.T) {
		// Expected: An empty settings struct should result in default values.
		settings := &api.CommonUpdateSettings{} // Empty struct, all fields are nil

		img := newImageFromCommonUpdateSettings(context.Background(), settings)

		assert.NotNil(t, img)
		assert.Equal(t, image.StrategySemVer, img.UpdateStrategy)
		assert.False(t, img.ForceUpdate)
	})

	t.Run("should resolve the calver strategy", func(t *testing.T) {
		// The calver layout travels in the image tag rather than in the
		// settings, so the settings only have to resolve the strategy itself.
		settings := &api.CommonUpdateSettings{
			UpdateStrategy: new(image.StrategyCalVer.String()),
		}

		img := newImageFromCommonUpdateSettings(context.Background(), settings)

		assert.NotNil(t, img)
		assert.Equal(t, image.StrategyCalVer, img.UpdateStrategy)
	})
}

func Test_mergeWBCSettings(t *testing.T) {
	// --- Nil / empty inputs ---

	t.Run("should return empty config when both are nil", func(t *testing.T) {
		merged := mergeWBCSettings(nil, nil)
		assert.Equal(t, &api.WriteBackConfig{}, merged)
	})

	t.Run("global nil method stays nil when app is nil", func(t *testing.T) {
		// Defaulting nil→argocd is newWBCFromSettings' job, not the merge function's.
		global := &api.WriteBackConfig{}
		merged := mergeWBCSettings(global, nil)
		assert.Nil(t, merged.Method)
		assert.NotSame(t, global, merged) // must be a copy
	})

	t.Run("global set method is returned as-is when app is nil", func(t *testing.T) {
		global := &api.WriteBackConfig{Method: new("git")}
		merged := mergeWBCSettings(global, nil)
		assert.Equal(t, "git", *merged.Method)
		assert.NotSame(t, global, merged)
	})

	t.Run("global nil method stays nil when app is non-nil with nil method", func(t *testing.T) {
		global := &api.WriteBackConfig{}
		app := &api.WriteBackConfig{}
		merged := mergeWBCSettings(global, app)
		assert.Nil(t, merged.Method)
	})

	// --- global is nil ---

	t.Run("app explicit method is used when global is nil", func(t *testing.T) {
		app := &api.WriteBackConfig{Method: new("git")}
		merged := mergeWBCSettings(nil, app)
		assert.Equal(t, "git", *merged.Method)
	})

	t.Run("app nil method stays nil when global is nil", func(t *testing.T) {
		// The caller (newWBCFromSettings) will treat nil as argocd.
		app := &api.WriteBackConfig{}
		merged := mergeWBCSettings(nil, app)
		assert.Nil(t, merged.Method)
	})

	// --- Method inheritance ---

	t.Run("app inherits global method when app method is nil", func(t *testing.T) {
		global := &api.WriteBackConfig{Method: new("git")}
		app := &api.WriteBackConfig{} // Method is nil — should inherit
		merged := mergeWBCSettings(global, app)
		assert.Equal(t, "git", *merged.Method)
	})

	t.Run("app method overrides global method when explicitly set", func(t *testing.T) {
		global := &api.WriteBackConfig{Method: new("git")}
		app := &api.WriteBackConfig{Method: new(WriteBackMethodArgoCD)}
		merged := mergeWBCSettings(global, app)
		assert.Equal(t, WriteBackMethodArgoCD, *merged.Method)
	})

	// --- GitConfig: nil/empty appWBC edge cases ---

	t.Run("global GitConfig is preserved when appWBC is nil", func(t *testing.T) {
		global := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				Repository: new("global-repo"),
				Branch:     new("global-branch"),
			},
		}
		merged := mergeWBCSettings(global, nil)
		require.NotNil(t, merged.GitConfig)
		assert.Equal(t, "global-repo", *merged.GitConfig.Repository)
		assert.Equal(t, "global-branch", *merged.GitConfig.Branch)
	})

	t.Run("app GitConfig is used when global is nil", func(t *testing.T) {
		app := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				Repository: new("app-repo"),
				Branch:     new("app-branch"),
			},
		}
		merged := mergeWBCSettings(nil, app)
		require.NotNil(t, merged.GitConfig)
		assert.Equal(t, "app-repo", *merged.GitConfig.Repository)
		assert.Equal(t, "app-branch", *merged.GitConfig.Branch)
	})

	// --- GitConfig field-level merge ---

	t.Run("app GitConfig fields override global GitConfig fields", func(t *testing.T) {
		global := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				Repository: new("global-repo"),
				Branch:     new("global-branch"),
			},
		}
		app := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				Branch: new("app-branch"),
			},
		}
		merged := mergeWBCSettings(global, app)
		require.NotNil(t, merged.GitConfig)
		assert.Equal(t, "git", *merged.Method)
		assert.Equal(t, "global-repo", *merged.GitConfig.Repository) // inherited
		assert.Equal(t, "app-branch", *merged.GitConfig.Branch)      // overridden
	})

	t.Run("global GitConfig is fully inherited when app has no GitConfig", func(t *testing.T) {
		global := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				Repository: new("global-repo"),
				Branch:     new("global-branch"),
			},
		}
		app := &api.WriteBackConfig{} // no GitConfig at all
		merged := mergeWBCSettings(global, app)
		require.NotNil(t, merged.GitConfig)
		assert.Equal(t, "global-repo", *merged.GitConfig.Repository)
		assert.Equal(t, "global-branch", *merged.GitConfig.Branch)
	})

	t.Run("app GitConfig is created when only app has GitConfig", func(t *testing.T) {
		global := &api.WriteBackConfig{Method: new("git")}
		app := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				Repository: new("app-repo"),
			},
		}
		merged := mergeWBCSettings(global, app)
		require.NotNil(t, merged.GitConfig)
		assert.Equal(t, "app-repo", *merged.GitConfig.Repository)
	})

	t.Run("WriteBackTarget is overridden by app when set", func(t *testing.T) {
		global := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				WriteBackTarget: new("helmvalues:global/values.yaml"),
			},
		}
		app := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				WriteBackTarget: new("helmvalues:app/values.yaml"),
			},
		}
		merged := mergeWBCSettings(global, app)
		require.NotNil(t, merged.GitConfig)
		assert.Equal(t, "helmvalues:app/values.yaml", *merged.GitConfig.WriteBackTarget)
	})

	t.Run("WriteBackTarget is inherited from global when app does not set it", func(t *testing.T) {
		global := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				WriteBackTarget: new("helmvalues:global/values.yaml"),
			},
		}
		app := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				Branch: new("app-branch"),
			},
		}
		merged := mergeWBCSettings(global, app)
		require.NotNil(t, merged.GitConfig)
		assert.Equal(t, "helmvalues:global/values.yaml", *merged.GitConfig.WriteBackTarget)
	})

	// --- PullRequest merge ---

	t.Run("app PullRequest GitHub should be set when global has none", func(t *testing.T) {
		global := &api.WriteBackConfig{Method: new("git")}
		app := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{GitHub: &api.PullRequestGitHub{}},
			},
		}
		merged := mergeWBCSettings(global, app)
		require.NotNil(t, merged.GitConfig)
		require.NotNil(t, merged.GitConfig.PullRequest)
		assert.NotNil(t, merged.GitConfig.PullRequest.GitHub)
		assert.Nil(t, merged.GitConfig.PullRequest.GitLab)
	})

	t.Run("app PullRequest GitLab should be set when global has none", func(t *testing.T) {
		global := &api.WriteBackConfig{Method: new("git")}
		app := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{GitLab: &api.PullRequestGitLab{}},
			},
		}
		merged := mergeWBCSettings(global, app)
		require.NotNil(t, merged.GitConfig)
		require.NotNil(t, merged.GitConfig.PullRequest)
		assert.Nil(t, merged.GitConfig.PullRequest.GitHub)
		assert.NotNil(t, merged.GitConfig.PullRequest.GitLab)
	})

	t.Run("app PullRequest GitHub should override global PullRequest GitHub", func(t *testing.T) {
		global := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{GitHub: &api.PullRequestGitHub{}},
			},
		}
		app := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{GitHub: &api.PullRequestGitHub{}},
			},
		}
		merged := mergeWBCSettings(global, app)
		require.NotNil(t, merged.GitConfig.PullRequest)
		assert.NotNil(t, merged.GitConfig.PullRequest.GitHub)
		assert.Nil(t, merged.GitConfig.PullRequest.GitLab)
	})

	t.Run("global PullRequest labels should be inherited when app has no PullRequest", func(t *testing.T) {
		global := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{
					GitHub: &api.PullRequestGitHub{},
					Labels: []string{"image-update"},
				},
			},
		}
		app := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{Branch: new("main")},
		}
		merged := mergeWBCSettings(global, app)
		require.NotNil(t, merged.GitConfig.PullRequest)
		assert.Equal(t, []string{"image-update"}, merged.GitConfig.PullRequest.Labels)
	})

	t.Run("app PullRequest labels should replace global PullRequest labels", func(t *testing.T) {
		global := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{
					GitHub: &api.PullRequestGitHub{},
					Labels: []string{"global-label"},
				},
			},
		}
		app := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{
					GitHub: &api.PullRequestGitHub{},
					Labels: []string{"app-label"},
				},
			},
		}
		merged := mergeWBCSettings(global, app)
		require.NotNil(t, merged.GitConfig.PullRequest)
		assert.Equal(t, []string{"app-label"}, merged.GitConfig.PullRequest.Labels)
	})

	// An app-level pullRequest block replaces the global one wholesale, so a block
	// without labels drops globally configured labels rather than inheriting them.
	t.Run("app PullRequest without labels should drop global PullRequest labels", func(t *testing.T) {
		global := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{
					GitHub: &api.PullRequestGitHub{},
					Labels: []string{"global-label"},
				},
			},
		}
		app := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{GitHub: &api.PullRequestGitHub{}},
			},
		}
		merged := mergeWBCSettings(global, app)
		require.NotNil(t, merged.GitConfig.PullRequest)
		assert.Empty(t, merged.GitConfig.PullRequest.Labels)
	})

	t.Run("merged PullRequest labels should be a deep copy of the app labels", func(t *testing.T) {
		appLabels := []string{"app-label"}
		app := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{
					GitHub: &api.PullRequestGitHub{},
					Labels: appLabels,
				},
			},
		}
		merged := mergeWBCSettings(&api.WriteBackConfig{}, app)
		appLabels[0] = "mutated"
		assert.Equal(t, []string{"app-label"}, merged.GitConfig.PullRequest.Labels)
	})

	t.Run("app PullRequest GitLab should replace global PullRequest GitHub", func(t *testing.T) {
		global := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{GitHub: &api.PullRequestGitHub{}},
			},
		}
		app := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{GitLab: &api.PullRequestGitLab{}},
			},
		}
		merged := mergeWBCSettings(global, app)
		require.NotNil(t, merged.GitConfig.PullRequest)
		// App-level PullRequest fully replaces global: GitLab is set, GitHub is cleared.
		assert.Nil(t, merged.GitConfig.PullRequest.GitHub)
		assert.NotNil(t, merged.GitConfig.PullRequest.GitLab)
	})

	t.Run("global PullRequest should be preserved when app PullRequest is nil", func(t *testing.T) {
		global := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{GitHub: &api.PullRequestGitHub{}},
			},
		}
		app := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{Branch: new("app-branch")},
		}
		merged := mergeWBCSettings(global, app)
		require.NotNil(t, merged.GitConfig.PullRequest)
		assert.NotNil(t, merged.GitConfig.PullRequest.GitHub)
		assert.Nil(t, merged.GitConfig.PullRequest.GitLab)
	})

	// --- Deep copy immutability ---

	t.Run("mutating merged Method does not affect global", func(t *testing.T) {
		global := &api.WriteBackConfig{Method: new("git")}
		merged := mergeWBCSettings(global, nil)
		newMethod := WriteBackMethodArgoCD
		merged.Method = &newMethod
		assert.Equal(t, "git", *global.Method)
	})

	t.Run("mutating merged GitConfig does not affect global GitConfig", func(t *testing.T) {
		global := &api.WriteBackConfig{
			GitConfig: &api.GitConfig{
				Repository: new("global-repo"),
				Branch:     new("global-branch"),
			},
		}
		merged := mergeWBCSettings(global, nil)
		require.NotNil(t, merged.GitConfig)
		newBranch := "mutated-branch"
		merged.GitConfig.Branch = &newBranch
		assert.Equal(t, "global-branch", *global.GitConfig.Branch)
	})
}

// Assisted-by: Gemini AI
func Test_newWBCFromSettings(t *testing.T) {
	// Helper to create a standard app and kubeClient for tests
	createTestAppAndClient := func() (*v1alpha1.Application, *kube.ImageUpdaterKubernetesClient) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "my-app", Namespace: "argocd-test"},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL: "https://github.com/argoproj/argo-cd.git",
					Path:    "some/path",
				},
			},
		}
		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
				Namespace: "argocd", // Different from app namespace to test full path generation
			},
		}
		return app, &kubeClient
	}

	t.Run("should return argocd method and default file path target when settings are empty", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{}
		wbc, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.NoError(t, err)
		assert.NotNil(t, wbc)
		assert.Equal(t, WriteBackApplication, wbc.Method)
		assert.Equal(t, "some/path/.argocd-source-argocd-test_my-app.yaml", wbc.Target)
	})

	t.Run("should return argocd method and default file path target when settings are nil", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		var settings *api.WriteBackConfig = nil
		wbc, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.NoError(t, err)
		assert.NotNil(t, wbc)
		assert.Equal(t, WriteBackApplication, wbc.Method)
		assert.Equal(t, "some/path/.argocd-source-argocd-test_my-app.yaml", wbc.Target)
	})

	t.Run("should set git method and keep default file path target when WriteBackTarget is nil", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("git"),
		}
		wbc, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.NoError(t, err)
		assert.Equal(t, WriteBackGit, wbc.Method)
		assert.Equal(t, "some/path/.argocd-source-argocd-test_my-app.yaml", wbc.Target)
	})

	t.Run("should set correct target for helmvalues", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				WriteBackTarget: new("helmvalues:another/values.yaml"),
			},
		}
		wbc, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.NoError(t, err)
		assert.Equal(t, WriteBackGit, wbc.Method)
		assert.Equal(t, "some/path/another/values.yaml", wbc.Target)
	})

	t.Run("should set correct kustomize base and keep default target", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				WriteBackTarget: new("kustomization:overlays/prod"),
			},
		}
		wbc, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.NoError(t, err)
		assert.Equal(t, WriteBackGit, wbc.Method)
		assert.Equal(t, "some/path/overlays/prod", wbc.KustomizeBase)
		assert.Equal(t, "some/path/.argocd-source-argocd-test_my-app.yaml", wbc.Target) // Target should be preserved
	})

	t.Run("should give applications sharing a kustomization target the same target key", func(t *testing.T) {
		settings := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				WriteBackTarget: new("kustomization:overlays/prod"),
			},
		}
		appA, kubeClient := createTestAppAndClient()
		appB := appA.DeepCopy()
		appB.Name = "my-other-app"
		wbcA, err := newWBCFromSettings(context.Background(), appA, kubeClient, nil, settings)
		require.NoError(t, err)
		wbcB, err := newWBCFromSettings(context.Background(), appB, kubeClient, nil, settings)
		require.NoError(t, err)
		assert.NotEqual(t, wbcA.Target, wbcB.Target)
		assert.Equal(t, wbcA.WriteBackTargetKey(), wbcB.WriteBackTargetKey())
	})

	for _, fileName := range []string{"kustomization.yaml", "kustomization.yml", "Kustomization"} {
		t.Run("should reject a bare write-back target that looks like a standard kustomization file: "+fileName, func(t *testing.T) {
			app, kubeClient := createTestAppAndClient()
			settings := &api.WriteBackConfig{
				Method: new("git"),
				GitConfig: &api.GitConfig{
					WriteBackTarget: new("overlays/prod/" + fileName),
				},
			}
			wbc, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
			assert.Error(t, err)
			assert.Nil(t, wbc)
			assert.Contains(t, err.Error(), "kustomization")
		})
	}

	t.Run("should parse git branch correctly", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				Branch: new("main:feature-branch"),
			},
		}
		wbc, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.NoError(t, err)
		assert.Equal(t, WriteBackGit, wbc.Method)
		assert.Equal(t, "main", wbc.GitBranch)
		assert.Equal(t, "feature-branch", wbc.GitWriteBranch)
	})

	t.Run("should handle invalid method string", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("unsupported"),
		}
		_, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.Error(t, err)
	})

	t.Run("pullRequest with colon branch format should error", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				Branch:      new("main:target"),
				PullRequest: &api.PullRequest{GitHub: &api.PullRequestGitHub{}},
			},
		}
		_, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.ErrorContains(t, err, "pullRequest mode does not support colon branch format")
	})

	t.Run("pullRequest with plain branch should not error on branch format", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				Branch:      new("main"),
				PullRequest: &api.PullRequest{GitHub: &api.PullRequestGitHub{}},
			},
		}
		wbc, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.NoError(t, err)
		assert.Equal(t, PRProviderGitHub, wbc.PRProvider)
	})

	t.Run("pullRequest github should set PRProviderGitHub", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{GitHub: &api.PullRequestGitHub{}},
			},
		}
		wbc, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.NoError(t, err)
		assert.Equal(t, PRProviderGitHub, wbc.PRProvider)
	})

	t.Run("pullRequest gitlab should set PRProviderGitLab", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{GitLab: &api.PullRequestGitLab{}},
			},
		}
		wbc, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.NoError(t, err)
		assert.Equal(t, PRProviderGitLab, wbc.PRProvider)
	})

	t.Run("pullRequest with no provider should error", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{},
			},
		}
		_, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.ErrorContains(t, err, "pullRequest must have exactly one provider configured, got 0")
	})

	t.Run("pullRequest azuredevops should set PRProviderAzureDevOps", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{AzureDevOps: &api.PullRequestAzureDevOps{}},
			},
		}
		wbc, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.NoError(t, err)
		assert.Equal(t, PRProviderAzureDevOps, wbc.PRProvider)
	})

	t.Run("pullRequest gitea should set PRProviderGitea", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{Gitea: &api.PullRequestGitea{}},
			},
		}
		wbc, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.NoError(t, err)
		assert.Equal(t, PRProviderGitea, wbc.PRProvider)
	})

	t.Run("pullRequest with both providers should error", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{
					GitHub: &api.PullRequestGitHub{},
					GitLab: &api.PullRequestGitLab{},
				},
			},
		}
		_, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.ErrorContains(t, err, "pullRequest must have exactly one provider configured, got 2")
	})

	t.Run("no pullRequest should leave PRProvider unsupported", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("git"),
		}
		wbc, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.NoError(t, err)
		assert.Equal(t, PRProviderUnsupported, wbc.PRProvider)
	})

	t.Run("pullRequest labels should be sanitized onto the write-back config", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{
					GitHub: &api.PullRequestGitHub{},
					Labels: []string{"image-update", " automated ", "", "image-update"},
				},
			},
		}
		wbc, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.NoError(t, err)
		assert.Equal(t, []string{"image-update", "automated"}, wbc.PRLabels)
	})

	t.Run("pullRequest without labels should leave PRLabels empty", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{GitHub: &api.PullRequestGitHub{}},
			},
		}
		wbc, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.NoError(t, err)
		assert.Empty(t, wbc.PRLabels)
	})

	t.Run("pullRequest labels containing only blanks should leave PRLabels empty", func(t *testing.T) {
		app, kubeClient := createTestAppAndClient()
		settings := &api.WriteBackConfig{
			Method: new("git"),
			GitConfig: &api.GitConfig{
				PullRequest: &api.PullRequest{
					GitHub: &api.PullRequestGitHub{},
					Labels: []string{"", "   "},
				},
			},
		}
		wbc, err := newWBCFromSettings(context.Background(), app, kubeClient, nil, settings)
		assert.NoError(t, err)
		assert.Nil(t, wbc.PRLabels)
	})
}

// Assisted-by: Gemini AI
func Test_newImageFromManifestTargetSettings(t *testing.T) {
	t.Run("should return the same image when settings are nil", func(t *testing.T) {
		image := &Image{
			HelmImageName: "image-helm",
		}
		img, err := newImageFromManifestTargetSettings(nil, image)
		assert.NoError(t, err)
		assert.Equal(t, image, img)
		assert.Same(t, image, img)
	})

	t.Run("should handle empty but non-nil settings struct", func(t *testing.T) {
		image := &Image{
			KustomizeImageName: "image-kustomize",
		}
		settings := &api.ManifestTarget{}
		img, err := newImageFromManifestTargetSettings(settings, image)
		assert.NoError(t, err)
		assert.Equal(t, image, img)
		assert.Same(t, image, img)
	})

	t.Run("should apply helm settings on top of image", func(t *testing.T) {
		image := &Image{
			HelmImageName: "image-helm",
			HelmImageTag:  "image-tag",
		}
		settings := &api.ManifestTarget{
			Helm: &api.HelmTarget{
				Name: new("child-helm"),
			},
		}
		img, err := newImageFromManifestTargetSettings(settings, image)
		assert.NoError(t, err)
		assert.Equal(t, "child-helm", img.HelmImageName)
		assert.Equal(t, "image-tag", img.HelmImageTag)
	})

	t.Run("should apply helm name and tag when spec is empty", func(t *testing.T) {
		image := &Image{
			HelmImageName: "image-helm-name",
			HelmImageTag:  "image-helm-tag",
		}
		settings := &api.ManifestTarget{
			Helm: &api.HelmTarget{
				Name: new("child-helm-name"),
				Tag:  new("child-helm-tag"),
			},
		}
		img, err := newImageFromManifestTargetSettings(settings, image)
		assert.NoError(t, err)
		assert.Equal(t, "child-helm-name", img.HelmImageName)
		assert.Equal(t, "child-helm-tag", img.HelmImageTag)
		assert.Empty(t, img.HelmImageSpec)
	})

	t.Run("should ignore helm name and tag when spec is present", func(t *testing.T) {
		settings := &api.ManifestTarget{
			Helm: &api.HelmTarget{
				Spec: new("child-helm-spec"),
				Name: new("should-be-ignored"),
				Tag:  new("should-be-ignored"),
			},
		}
		img, err := newImageFromManifestTargetSettings(settings, &Image{HelmImageName: "image-helm-name", HelmImageTag: "image-helm-tag"})
		assert.NoError(t, err)
		assert.Equal(t, "child-helm-spec", img.HelmImageSpec)
		assert.Equal(t, "image-helm-name", img.HelmImageName)
		assert.Equal(t, "image-helm-tag", img.HelmImageTag)
	})

	t.Run("should apply kustomize settings on top of image", func(t *testing.T) {
		image := &Image{
			KustomizeImageName: "image-kustomize",
		}
		settings := &api.ManifestTarget{
			Kustomize: &api.KustomizeTarget{
				Name: new("child-kustomize"),
			},
		}
		img, err := newImageFromManifestTargetSettings(settings, image)
		assert.NoError(t, err)
		assert.Equal(t, "child-kustomize", img.KustomizeImageName)
	})

	t.Run("should populate HelmChartName from settings", func(t *testing.T) {
		settings := &api.ManifestTarget{
			Helm: &api.HelmTarget{
				ChartName: strPtr("my-chart"),
				Name:      strPtr("image.name"),
				Tag:       strPtr("image.tag"),
			},
		}
		img, err := newImageFromManifestTargetSettings(settings, &Image{})
		assert.NoError(t, err)
		assert.Equal(t, "my-chart", img.HelmChartName)
		assert.Equal(t, "image.name", img.HelmImageName)
		assert.Equal(t, "image.tag", img.HelmImageTag)
	})

	t.Run("should not overwrite HelmChartName when settings has no ChartName", func(t *testing.T) {
		settings := &api.ManifestTarget{
			Helm: &api.HelmTarget{
				Name: strPtr("image.name"),
			},
		}
		img, err := newImageFromManifestTargetSettings(settings, &Image{HelmChartName: "inherited-chart"})
		assert.NoError(t, err)
		assert.Equal(t, "inherited-chart", img.HelmChartName)
	})

	t.Run("should populate HelmSourceIndex from settings", func(t *testing.T) {
		idx := int32(2)
		settings := &api.ManifestTarget{
			Helm: &api.HelmTarget{
				SourceIndex: &idx,
				Name:        strPtr("image.name"),
				Tag:         strPtr("image.tag"),
			},
		}
		img, err := newImageFromManifestTargetSettings(settings, &Image{HelmSourceIndex: -1})
		assert.NoError(t, err)
		assert.Equal(t, 2, img.HelmSourceIndex)
	})

	t.Run("should not overwrite HelmSourceIndex when settings has no SourceIndex", func(t *testing.T) {
		settings := &api.ManifestTarget{
			Helm: &api.HelmTarget{
				Name: strPtr("image.name"),
			},
		}
		img, err := newImageFromManifestTargetSettings(settings, &Image{HelmSourceIndex: 1})
		assert.NoError(t, err)
		assert.Equal(t, 1, img.HelmSourceIndex)
	})

	t.Run("should return error when both helm and kustomize are set", func(t *testing.T) {
		settings := &api.ManifestTarget{
			Helm: &api.HelmTarget{
				Name: new("child-helm"),
			},
			Kustomize: &api.KustomizeTarget{
				Name: new("child-kustomize"),
			},
		}
		_, err := newImageFromManifestTargetSettings(settings, nil)
		assert.Error(t, err)
	})

	t.Run("should apply plugin name and tag settings", func(t *testing.T) {
		img := &Image{}
		settings := &api.ManifestTarget{
			Plugin: &api.PluginTarget{
				Name: new("IMAGE_NAME"),
				Tag:  new("IMAGE_TAG"),
			},
		}
		result, err := newImageFromManifestTargetSettings(settings, img)
		assert.NoError(t, err)
		assert.Equal(t, "IMAGE_NAME", result.PluginEnvName)
		assert.Equal(t, "IMAGE_TAG", result.PluginEnvTag)
		assert.Empty(t, result.PluginEnvSpec)
	})

	t.Run("should apply plugin spec and ignore name/tag", func(t *testing.T) {
		img := &Image{}
		settings := &api.ManifestTarget{
			Plugin: &api.PluginTarget{
				Spec: new("IMAGE_SPEC"),
				Name: new("should-be-ignored"),
				Tag:  new("should-be-ignored"),
			},
		}
		result, err := newImageFromManifestTargetSettings(settings, img)
		assert.NoError(t, err)
		assert.Equal(t, "IMAGE_SPEC", result.PluginEnvSpec)
		assert.Empty(t, result.PluginEnvName)
		assert.Empty(t, result.PluginEnvTag)
	})

	t.Run("should return error when plugin and helm are both set", func(t *testing.T) {
		settings := &api.ManifestTarget{
			Plugin: &api.PluginTarget{
				Name: new("IMAGE_NAME"),
			},
			Helm: &api.HelmTarget{
				Name: new("image.name"),
			},
		}
		_, err := newImageFromManifestTargetSettings(settings, nil)
		assert.Error(t, err)
	})
}

// Assisted-by: Gemini AI
func Test_nameMatchesPattern(t *testing.T) {
	testCases := []struct {
		name    string
		appName string
		pattern string
		want    bool
		wantErr bool
	}{
		{
			name:    "Exact match",
			appName: "my-app",
			pattern: "my-app",
			want:    true,
		},
		{
			name:    "No match",
			appName: "other-app",
			pattern: "my-app",
			want:    false,
		},
		{
			name:    "Star wildcard match",
			appName: "my-app-production",
			pattern: "my-app-*",
			want:    true,
		},
		{
			name:    "Star wildcard no match",
			appName: "other-app",
			pattern: "my-app-*",
			want:    false,
		},
		{
			name:    "Question mark wildcard match",
			appName: "app-v1",
			pattern: "app-v?",
			want:    true,
		},
		{
			name:    "Question mark wildcard no match",
			appName: "app-v12",
			pattern: "app-v?",
			want:    false,
		},
		{
			name:    "Character set match",
			appName: "color-red",
			pattern: "color-[rbg]ed",
			want:    true,
		},
		{
			name:    "Character set no match",
			appName: "color-yellow",
			pattern: "color-[rbg]ed",
			want:    false,
		},
		{
			name:    "Character range match",
			appName: "pod-3",
			pattern: "pod-[0-9]",
			want:    true,
		},
		{
			name:    "Character range no match",
			appName: "pod-a",
			pattern: "pod-[0-9]",
			want:    false,
		},
		{
			name:    "Invalid pattern should not match and not panic",
			appName: "any-app",
			pattern: "my-app-[", // This is an invalid glob pattern
			want:    false,
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := nameMatchesPattern(context.Background(), tc.appName, tc.pattern)
			if (err != nil) != tc.wantErr {
				t.Errorf("nameMatchesPattern() error = %v, wantErr %v", err, tc.wantErr)
				return
			}
			if got != tc.want {
				t.Errorf("nameMatchesPattern(%q, %q) = %v; want %v", tc.appName, tc.pattern, got, tc.want)
			}
		})
	}
}

// Assisted-by: Gemini AI
func Test_nameMatchesPatterns(t *testing.T) {
	testCases := []struct {
		name     string
		appName  string
		patterns []string
		want     bool
	}{
		{
			name:     "Empty patterns list should return true",
			appName:  "any-app",
			patterns: []string{},
			want:     true,
		},
		{
			name:     "Nil patterns list should return true",
			appName:  "any-app",
			patterns: nil,
			want:     true,
		},
		{
			name:     "Match on first pattern",
			appName:  "app-prod",
			patterns: []string{"app-prod", "app-staging", "app-dev"},
			want:     true,
		},
		{
			name:     "Match on last pattern with wildcard",
			appName:  "app-dev-feature-branch",
			patterns: []string{"app-prod", "app-staging", "app-dev-*"},
			want:     true,
		},
		{
			name:     "No match in list",
			appName:  "infra-service",
			patterns: []string{"app-prod", "app-staging", "app-dev"},
			want:     false,
		},
		{
			name:     "List contains an invalid pattern but a valid one matches first",
			appName:  "app-prod",
			patterns: []string{"app-prod", "app-["},
			want:     true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := nameMatchesPatterns(context.Background(), tc.appName, tc.patterns)
			if got != tc.want {
				t.Errorf("nameMatchesPatterns(%q, %v) = %v; want %v", tc.appName, tc.patterns, got, tc.want)
			}
		})
	}
}

// Assisted-by: Gemini AI
func Test_nameMatchesLabels(t *testing.T) {
	ctx := context.Background()

	testCases := []struct {
		name      string
		appLabels map[string]string
		selector  *v1.LabelSelector
		want      bool
	}{
		{
			name:      "Nil selector should match",
			appLabels: map[string]string{"env": "prod"},
			selector:  nil,
			want:      true,
		},
		{
			name:      "Empty selector should match",
			appLabels: map[string]string{"env": "prod"},
			selector:  &v1.LabelSelector{},
			want:      true,
		},
		{
			name:      "MatchLabels: simple match",
			appLabels: map[string]string{"env": "prod", "tier": "frontend"},
			selector: &v1.LabelSelector{
				MatchLabels: map[string]string{"env": "prod"},
			},
			want: true,
		},
		{
			name:      "MatchLabels: exact match on multiple labels",
			appLabels: map[string]string{"env": "prod", "tier": "frontend"},
			selector: &v1.LabelSelector{
				MatchLabels: map[string]string{"env": "prod", "tier": "frontend"},
			},
			want: true,
		},
		{
			name:      "MatchLabels: mismatch on value",
			appLabels: map[string]string{"env": "staging"},
			selector: &v1.LabelSelector{
				MatchLabels: map[string]string{"env": "prod"},
			},
			want: false,
		},
		{
			name:      "MatchLabels: mismatch on missing key",
			appLabels: map[string]string{"tier": "frontend"},
			selector: &v1.LabelSelector{
				MatchLabels: map[string]string{"env": "prod"},
			},
			want: false,
		},
		{
			name:      "MatchExpressions: 'In' operator match",
			appLabels: map[string]string{"env": "staging"},
			selector: &v1.LabelSelector{
				MatchExpressions: []v1.LabelSelectorRequirement{
					{Key: "env", Operator: v1.LabelSelectorOpIn, Values: []string{"prod", "staging"}},
				},
			},
			want: true,
		},
		{
			name:      "MatchExpressions: 'In' operator mismatch",
			appLabels: map[string]string{"env": "dev"},
			selector: &v1.LabelSelector{
				MatchExpressions: []v1.LabelSelectorRequirement{
					{Key: "env", Operator: v1.LabelSelectorOpIn, Values: []string{"prod", "staging"}},
				},
			},
			want: false,
		},
		{
			name:      "MatchExpressions: 'NotIn' operator match",
			appLabels: map[string]string{"env": "dev"},
			selector: &v1.LabelSelector{
				MatchExpressions: []v1.LabelSelectorRequirement{
					{Key: "env", Operator: v1.LabelSelectorOpNotIn, Values: []string{"prod", "staging"}},
				},
			},
			want: true,
		},
		{
			name:      "MatchExpressions: 'NotIn' operator mismatch",
			appLabels: map[string]string{"env": "prod"},
			selector: &v1.LabelSelector{
				MatchExpressions: []v1.LabelSelectorRequirement{
					{Key: "env", Operator: v1.LabelSelectorOpNotIn, Values: []string{"prod", "staging"}},
				},
			},
			want: false,
		},
		{
			name:      "MatchExpressions: 'Exists' operator match",
			appLabels: map[string]string{"env": "prod"},
			selector: &v1.LabelSelector{
				MatchExpressions: []v1.LabelSelectorRequirement{
					{Key: "env", Operator: v1.LabelSelectorOpExists},
				},
			},
			want: true,
		},
		{
			name:      "MatchExpressions: 'Exists' operator mismatch",
			appLabels: map[string]string{"tier": "frontend"},
			selector: &v1.LabelSelector{
				MatchExpressions: []v1.LabelSelectorRequirement{
					{Key: "env", Operator: v1.LabelSelectorOpExists},
				},
			},
			want: false,
		},
		{
			name:      "MatchExpressions: 'DoesNotExist' operator match",
			appLabels: map[string]string{"tier": "frontend"},
			selector: &v1.LabelSelector{
				MatchExpressions: []v1.LabelSelectorRequirement{
					{Key: "env", Operator: v1.LabelSelectorOpDoesNotExist},
				},
			},
			want: true,
		},
		{
			name:      "MatchExpressions: 'DoesNotExist' operator mismatch",
			appLabels: map[string]string{"env": "prod"},
			selector: &v1.LabelSelector{
				MatchExpressions: []v1.LabelSelectorRequirement{
					{Key: "env", Operator: v1.LabelSelectorOpDoesNotExist},
				},
			},
			want: false,
		},
		{
			name:      "Combined MatchLabels and MatchExpressions: both match",
			appLabels: map[string]string{"env": "prod", "tier": "frontend"},
			selector: &v1.LabelSelector{
				MatchLabels: map[string]string{"env": "prod"},
				MatchExpressions: []v1.LabelSelectorRequirement{
					{Key: "tier", Operator: v1.LabelSelectorOpIn, Values: []string{"frontend", "backend"}},
				},
			},
			want: true,
		},
		{
			name:      "Combined MatchLabels and MatchExpressions: one mismatch",
			appLabels: map[string]string{"env": "prod", "tier": "database"},
			selector: &v1.LabelSelector{
				MatchLabels: map[string]string{"env": "prod"},
				MatchExpressions: []v1.LabelSelectorRequirement{
					{Key: "tier", Operator: v1.LabelSelectorOpIn, Values: []string{"frontend", "backend"}},
				},
			},
			want: false,
		},
		{
			name:      "Invalid selector should not match",
			appLabels: map[string]string{"env": "prod"},
			selector: &v1.LabelSelector{
				MatchExpressions: []v1.LabelSelectorRequirement{
					{Key: "env", Operator: "InvalidOperator", Values: []string{"prod"}},
				},
			},
			want: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := nameMatchesLabels(ctx, tc.appLabels, tc.selector)
			if got != tc.want {
				t.Errorf("nameMatchesLabels() = %v, want %v", got, tc.want)
			}
		})
	}
}

// Assisted-by: Gemini AI
func Test_processApplicationForUpdate(t *testing.T) {
	// Define common applications and references to be used across test cases
	kustomizeApp := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "kustomize-app", Namespace: "testns"},
		Status:     v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeKustomize},
	}
	helmApp := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "helm-app", Namespace: "testns"},
		Status:     v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeHelm},
	}
	unsupportedApp := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "unsupported-app", Namespace: "testns"},
		Status:     v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeDirectory},
	}

	appRefWithImages := api.ApplicationRef{
		NamePattern: "some-app",
		Images: []api.ImageConfig{
			{Alias: "web", ImageName: "nginx:1.21.0"},
			{Alias: "db", ImageName: "postgres:14"},
		},
	}

	appRefWithoutImages := api.ApplicationRef{
		NamePattern: "some-app-no-images",
		Images:      nil,
	}

	// Define the test cases
	testCases := []struct {
		name              string
		app               *v1alpha1.Application
		appRef            api.ApplicationRef
		appNSName         string
		initialApps       map[string]ApplicationImages
		expectedAppsCount int
		expectKey         bool
		expectedImagesLen int
	}{
		{
			name:              "Supported Kustomize app should be added",
			app:               kustomizeApp,
			appRef:            appRefWithImages,
			appNSName:         "testns/kustomize-app",
			initialApps:       make(map[string]ApplicationImages),
			expectedAppsCount: 1,
			expectKey:         true,
			expectedImagesLen: 2,
		},
		{
			name:              "Supported Helm app should be added",
			app:               helmApp,
			appRef:            appRefWithImages,
			appNSName:         "testns/helm-app",
			initialApps:       make(map[string]ApplicationImages),
			expectedAppsCount: 1,
			expectKey:         true,
			expectedImagesLen: 2,
		},
		{
			name:              "Unsupported app type should be skipped",
			app:               unsupportedApp,
			appRef:            appRefWithImages,
			appNSName:         "testns/unsupported-app",
			initialApps:       make(map[string]ApplicationImages),
			expectedAppsCount: 0,
			expectKey:         false,
		},
		{
			name:              "Supported app with no images in ref should be skipped",
			app:               kustomizeApp,
			appRef:            appRefWithoutImages,
			appNSName:         "testns/kustomize-app-no-images",
			initialApps:       make(map[string]ApplicationImages),
			expectedAppsCount: 0,
			expectKey:         false,
			expectedImagesLen: 0,
		},
		{
			name:      "Should add to a pre-populated map without affecting existing entries",
			app:       kustomizeApp,
			appRef:    appRefWithImages,
			appNSName: "testns/kustomize-app",
			initialApps: map[string]ApplicationImages{
				"testns/existing-app": {Application: *helmApp},
			},
			expectedAppsCount: 2,
			expectKey:         true,
			expectedImagesLen: 2,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			appsForUpdate := tc.initialApps

			processApplicationForUpdate(ctx, nil, tc.app, tc.appRef, nil, nil, nil, tc.appNSName, appsForUpdate, nil)

			assert.Len(t, appsForUpdate, tc.expectedAppsCount, "The final map should have the expected number of applications")

			if tc.expectKey {
				require.Contains(t, appsForUpdate, tc.appNSName, "The application should be present in the map")
				processedApp := appsForUpdate[tc.appNSName]
				assert.Equal(t, *tc.app, processedApp.Application, "The application data in the map should match the input")
				assert.Len(t, processedApp.Images, tc.expectedImagesLen, "The application should have the correct number of images")

				// Verify one of the images to ensure parsing was correct
				if tc.expectedImagesLen > 0 {
					assert.Equal(t, "nginx", processedApp.Images[0].ImageName)
					assert.Equal(t, "web", processedApp.Images[0].ImageAlias)
				}
			} else {
				assert.NotContains(t, appsForUpdate, tc.appNSName, "The unsupported application should not be in the map")
			}
		})
	}

	// Ensure early return when webhook filters out all images (empty imageList)
	t.Run("Should skip adding app when webhook filters out all images", func(t *testing.T) {
		ctx := context.Background()
		appsForUpdate := make(map[string]ApplicationImages)
		webhook := &WebhookEvent{RegistryURL: "ghcr.io", Repository: "redis"}
		appNSName := "testns/kustomize-app"

		processApplicationForUpdate(ctx, nil, kustomizeApp, appRefWithImages, nil, nil, nil, appNSName, appsForUpdate, webhook)

		assert.Len(t, appsForUpdate, 0)
		assert.NotContains(t, appsForUpdate, appNSName)
	})
}

// Assisted-by: Gemini AI
func Test_calculateSpecificity(t *testing.T) {
	testCases := []struct {
		name      string
		appRef    api.ApplicationRef
		wantScore int
	}{
		{
			name:      "Exact name, no labels",
			appRef:    api.ApplicationRef{NamePattern: "app-one"},
			wantScore: 1_000_000 + 7, // 1M for exact match, 7 for "app-one"
		},
		{
			name:      "Simple wildcard, no labels",
			appRef:    api.ApplicationRef{NamePattern: "app-*"},
			wantScore: 4, // 4 for "app-"
		},
		{
			name:      "More specific wildcard, no labels",
			appRef:    api.ApplicationRef{NamePattern: "app-prod-*"},
			wantScore: 9, // 9 for "app-prod-"
		},
		{
			name:      "Question mark wildcard",
			appRef:    api.ApplicationRef{NamePattern: "app-v?"},
			wantScore: 5, // 5 for "app-v"
		},
		{
			name:      "Character set wildcard",
			appRef:    api.ApplicationRef{NamePattern: "app-[abc]"},
			wantScore: 4, // 4 for "app-"
		},
		{
			name:      "Wildcard only",
			appRef:    api.ApplicationRef{NamePattern: "*"},
			wantScore: 0,
		},
		{
			name:      "Exact name with empty label selector",
			appRef:    api.ApplicationRef{NamePattern: "app-one", LabelSelectors: &v1.LabelSelector{}},
			wantScore: 1_000_000 + 7 + 10_000, // +10k for selector presence
		},
		{
			name: "Exact name with one MatchLabel",
			appRef: api.ApplicationRef{
				NamePattern:    "app-one",
				LabelSelectors: &v1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}},
			},
			wantScore: 1_000_000 + 7 + 10_000 + 100, // +100 for the label
		},
		{
			name: "Wildcard name with one MatchLabel",
			appRef: api.ApplicationRef{
				NamePattern:    "app-*",
				LabelSelectors: &v1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}},
			},
			wantScore: 4 + 10_000 + 100,
		},
		{
			name: "Wildcard name with one MatchExpression",
			appRef: api.ApplicationRef{
				NamePattern: "app-*",
				LabelSelectors: &v1.LabelSelector{
					MatchExpressions: []v1.LabelSelectorRequirement{{Key: "env", Operator: "In", Values: []string{"prod"}}},
				},
			},
			wantScore: 4 + 10_000 + 100, // +100 for the expression
		},
		{
			name: "Wildcard name with complex selector",
			appRef: api.ApplicationRef{
				NamePattern: "app-*",
				LabelSelectors: &v1.LabelSelector{
					MatchLabels:      map[string]string{"env": "prod", "tier": "backend"},
					MatchExpressions: []v1.LabelSelectorRequirement{{Key: "region", Operator: "Exists"}},
				},
			},
			wantScore: 4 + 10_000 + (2 * 100) + (1 * 100), // 10_000 + 200 + 100 + 4 = 10_304
		},
		{
			name:      "Empty pattern is an exact match",
			appRef:    api.ApplicationRef{NamePattern: ""},
			wantScore: 1_000_000,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := calculateSpecificity(tc.appRef)
			assert.Equal(t, tc.wantScore, got)
		})
	}
}

// Assisted-by: Gemini AI
func Test_sortApplicationRefs(t *testing.T) {
	// Define a set of ApplicationRefs with varying specificity for use in test cases.
	// The scores are calculated based on the logic in calculateSpecificity.
	refExactWithLabels := api.ApplicationRef{
		NamePattern: "app-one",
		LabelSelectors: &v1.LabelSelector{
			MatchLabels: map[string]string{"env": "prod"},
		},
	} // Highest score: 1_010_107

	refExact := api.ApplicationRef{
		NamePattern: "app-one",
	} // High score: 1_000_007

	refWildcardWithLabels := api.ApplicationRef{
		NamePattern: "app-*",
		LabelSelectors: &v1.LabelSelector{
			MatchLabels: map[string]string{"env": "prod"},
		},
	} // Medium-high score: 10_104

	refWildcardSpecific := api.ApplicationRef{
		NamePattern: "app-prod-*",
	} // Medium-low score: 9

	refWildcardGeneral := api.ApplicationRef{
		NamePattern: "app-*",
	} // Low score: 4

	refWildcardSingleChar := api.ApplicationRef{
		NamePattern: "app-?",
	} // Low score: 4 (same as app-*)

	refWildcardBroadest := api.ApplicationRef{
		NamePattern: "*",
	} // Lowest score: 0

	testCases := []struct {
		name      string
		inputRefs []api.ApplicationRef
		wantRefs  []api.ApplicationRef
	}{
		{
			name:      "Sorts from most to least specific",
			inputRefs: []api.ApplicationRef{refWildcardGeneral, refExact, refWildcardBroadest, refExactWithLabels, refWildcardSpecific, refWildcardWithLabels},
			wantRefs:  []api.ApplicationRef{refExactWithLabels, refExact, refWildcardWithLabels, refWildcardSpecific, refWildcardGeneral, refWildcardBroadest},
		},
		{
			name:      "Maintains stable order for equal scores (case 1)",
			inputRefs: []api.ApplicationRef{refWildcardGeneral, refWildcardSingleChar}, // app-*, then app-?
			wantRefs:  []api.ApplicationRef{refWildcardGeneral, refWildcardSingleChar}, // Should remain in the same order
		},
		{
			name:      "Maintains stable order for equal scores (case 2)",
			inputRefs: []api.ApplicationRef{refWildcardSingleChar, refWildcardGeneral}, // app-?, then app-*
			wantRefs:  []api.ApplicationRef{refWildcardSingleChar, refWildcardGeneral}, // Should remain in the same order
		},
		{
			name:      "Handles empty slice",
			inputRefs: []api.ApplicationRef{},
			wantRefs:  []api.ApplicationRef{},
		},
		{
			name:      "Handles nil slice",
			inputRefs: nil,
			wantRefs:  []api.ApplicationRef{},
		},
		{
			name:      "Handles slice with one element",
			inputRefs: []api.ApplicationRef{refWildcardGeneral},
			wantRefs:  []api.ApplicationRef{refWildcardGeneral},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := sortApplicationRefs(tc.inputRefs)
			assert.Equal(t, tc.wantRefs, got, "The sorted slice should match the expected order")
		})
	}
}

// Assisted-by: Gemini AI
func Test_FilterApplicationsForUpdate(t *testing.T) {
	const fakeCosignPEM = "-----BEGIN PUBLIC KEY-----\nfake\n-----END PUBLIC KEY-----"
	// Define common applications to be used across test cases
	appProd := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "app-prod", Namespace: "testns", Labels: map[string]string{"env": "prod"}},
		Spec: v1alpha1.ApplicationSpec{
			Source: &v1alpha1.ApplicationSource{
				RepoURL:        "https://github.com/example/repo.git",
				TargetRevision: "main",
				Path:           "kustomize",
			},
		},
		Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeKustomize},
	}
	appStaging := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "app-staging", Namespace: "testns", Labels: map[string]string{"env": "staging"}},
		Spec: v1alpha1.ApplicationSpec{
			Source: &v1alpha1.ApplicationSource{
				RepoURL:        "https://github.com/example/repo.git",
				TargetRevision: "main",
				Path:           "helm",
			},
		},
		Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeHelm},
	}
	otherProd := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "other-prod", Namespace: "testns", Labels: map[string]string{"env": "prod"}},
		Spec: v1alpha1.ApplicationSpec{
			Source: &v1alpha1.ApplicationSource{
				RepoURL:        "https://github.com/example/repo.git",
				TargetRevision: "main",
				Path:           "kustomize",
			},
		},
		Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeKustomize},
	}
	unsupportedApp := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "unsupported-app", Namespace: "testns", Labels: map[string]string{"env": "prod"}},
		Spec: v1alpha1.ApplicationSpec{
			Source: &v1alpha1.ApplicationSource{
				RepoURL:        "https://github.com/example/repo.git",
				TargetRevision: "main",
				Path:           "directory",
			},
		},
		Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeDirectory},
	}

	testCases := []struct {
		name            string
		initialApps     []client.Object
		imageUpdaterCR  *api.ImageUpdater
		secrets         []runtime.Object // K8s secrets available to the kube client, e.g. for cosign key lookups
		expectedKeys    []string
		expectedImages  map[string]int // map[appKey]expectedImageCount, for specificity check
		expectNilResult bool
		expectError     bool
	}{
		{
			name:        "Fast path for exact name matches",
			initialApps: []client.Object{appProd, appStaging},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{NamePattern: "app-prod", Images: []api.ImageConfig{{Alias: "nginx", ImageName: "nginx:1.0"}}},
					},
				},
			},
			expectedKeys: []string{"testns/app-prod"},
		},
		{
			name:        "Slow path with wildcard name pattern",
			initialApps: []client.Object{appProd, appStaging, otherProd},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{NamePattern: "app-*", Images: []api.ImageConfig{{Alias: "nginx", ImageName: "nginx:1.0"}}},
					},
				},
			},
			expectedKeys: []string{"testns/app-prod", "testns/app-staging"},
		},
		{
			name:        "Slow path with label selector",
			initialApps: []client.Object{appProd, appStaging, otherProd},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{NamePattern: "*", LabelSelectors: &v1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}}, Images: []api.ImageConfig{{Alias: "nginx", ImageName: "nginx:1.0"}}},
					},
				},
			},
			expectedKeys: []string{"testns/app-prod", "testns/other-prod"},
		},
		{
			name:        "Specificity rule is applied correctly",
			initialApps: []client.Object{appProd},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						// General rule with 1 image
						{NamePattern: "app-*", Images: []api.ImageConfig{{Alias: "nginx", ImageName: "nginx:1.0"}}},
						// Specific rule with 2 images
						{NamePattern: "app-prod", Images: []api.ImageConfig{{Alias: "nginx", ImageName: "nginx:1.0"}, {Alias: "redis", ImageName: "redis:6"}}},
					},
				},
			},
			expectedKeys:   []string{"testns/app-prod"},
			expectedImages: map[string]int{"testns/app-prod": 2}, // Should match the more specific rule
		},
		{
			name:        "Unsupported application type is skipped",
			initialApps: []client.Object{appProd, unsupportedApp},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{NamePattern: "*", LabelSelectors: &v1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}}, Images: []api.ImageConfig{{Alias: "nginx", ImageName: "nginx:1.0"}}},
					},
				},
			},
			expectedKeys: []string{"testns/app-prod"},
		},
		{
			name:        "No applications in namespace returns nil result",
			initialApps: nil,
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{NamePattern: "*"},
					},
				},
			},
			expectNilResult: true,
		},
		{
			name:        "No matching applications found returns empty map",
			initialApps: []client.Object{appStaging},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{NamePattern: "app-prod"},
					},
				},
			},
			expectedKeys: []string{},
		},
		{
			name:        "Error on invalid name pattern",
			initialApps: []client.Object{appProd, appStaging},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{NamePattern: "app-[", Images: []api.ImageConfig{{Alias: "nginx", ImageName: "nginx:1.0"}}},
					},
				},
			},
			expectError: true,
		},
		{
			name: "UseAnnotations: reads from annotations and ignores CR settings",
			initialApps: []client.Object{
				&v1alpha1.Application{
					ObjectMeta: v1.ObjectMeta{
						Name:      "annotated-app",
						Namespace: "testns",
						Annotations: map[string]string{
							ImageUpdaterAnnotation:                                "web=nginx:1.21,api=quay.io/myorg/api:v2.0",
							ImageUpdaterAnnotationPrefix + "/update-strategy":     "latest",
							ImageUpdaterAnnotationPrefix + "/force-update":        "true",
							ImageUpdaterAnnotationPrefix + "/web.update-strategy": "semver",
							ImageUpdaterAnnotationPrefix + "/web.helm.image-name": "image.repository",
							ImageUpdaterAnnotationPrefix + "/web.helm.image-tag":  "image.tag",
							WriteBackMethodAnnotation:                             "git",
							WriteBackTargetAnnotation:                             "helmvalues:./values.yaml",
							GitBranchAnnotation:                                   "main",
						},
					},
					Spec: v1alpha1.ApplicationSpec{
						Source: &v1alpha1.ApplicationSource{
							RepoURL:        "https://github.com/example/repo.git",
							TargetRevision: "main",
							Path:           "helm",
						},
					},
					Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeHelm},
				},
			},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					CommonUpdateSettings: &api.CommonUpdateSettings{
						UpdateStrategy: new("digest"), // Should be ignored
						ForceUpdate:    new(false),    // Should be ignored
					},
					WriteBackConfig: &api.WriteBackConfig{
						Method: new("argocd"), // Should be ignored
					},
					ApplicationRefs: []api.ApplicationRef{
						{
							NamePattern: "annotated-app",
							// These CR settings should be completely ignored
							CommonUpdateSettings: &api.CommonUpdateSettings{
								UpdateStrategy: new("name"), // Should be ignored
							},
							WriteBackConfig: &api.WriteBackConfig{
								Method: new("argocd"), // Should be ignored
							},
							Images: []api.ImageConfig{
								{Alias: "redis", ImageName: "redis:6"}, // Should be ignored
							},
							UseAnnotations: new(true),
						},
					},
				},
			},
			expectedKeys:   []string{"testns/annotated-app"},
			expectedImages: map[string]int{"testns/annotated-app": 2}, // Should have 2 images from annotations
		},
		{
			name: "UseAnnotations: per-image settings override application-wide settings",
			initialApps: []client.Object{
				&v1alpha1.Application{
					ObjectMeta: v1.ObjectMeta{
						Name:      "priority-test-app",
						Namespace: "testns",
						Annotations: map[string]string{
							ImageUpdaterAnnotation:                                "web=nginx:1.21,api=quay.io/myorg/api:v2.0",
							ImageUpdaterAnnotationPrefix + "/update-strategy":     "latest", // Application-wide
							ImageUpdaterAnnotationPrefix + "/force-update":        "false",  // Application-wide
							ImageUpdaterAnnotationPrefix + "/web.update-strategy": "semver", // Per-image override
							ImageUpdaterAnnotationPrefix + "/web.force-update":    "true",   // Per-image override
							ImageUpdaterAnnotationPrefix + "/api.allow-tags":      "v2.*",   // Per-image setting
						},
					},
					Spec: v1alpha1.ApplicationSpec{
						Source: &v1alpha1.ApplicationSource{
							RepoURL:        "https://github.com/example/repo.git",
							TargetRevision: "main",
							Path:           "kustomize",
						},
					},
					Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeKustomize},
				},
			},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{
							NamePattern:    "priority-test-app",
							UseAnnotations: new(true),
						},
					},
				},
			},
			expectedKeys:   []string{"testns/priority-test-app"},
			expectedImages: map[string]int{"testns/priority-test-app": 2},
		},
		{
			name: "UseAnnotations: only namePattern and labelSelectors used from CR",
			initialApps: []client.Object{
				&v1alpha1.Application{
					ObjectMeta: v1.ObjectMeta{
						Name:      "labeled-app",
						Namespace: "testns",
						Labels: map[string]string{
							"env": "prod",
						},
						Annotations: map[string]string{
							ImageUpdaterAnnotation: "web=nginx:1.21",
						},
					},
					Spec: v1alpha1.ApplicationSpec{
						Source: &v1alpha1.ApplicationSource{
							RepoURL:        "https://github.com/example/repo.git",
							TargetRevision: "main",
							Path:           "kustomize",
						},
					},
					Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeKustomize},
				},
			},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{
							NamePattern: "*", // This is used for matching
							LabelSelectors: &v1.LabelSelector{ // This is used for matching
								MatchLabels: map[string]string{"env": "prod"},
							},
							Images: []api.ImageConfig{
								{Alias: "redis", ImageName: "redis:6"}, // Should be ignored
							},
							UseAnnotations: new(true),
						},
					},
				},
			},
			expectedKeys:   []string{"testns/labeled-app"},
			expectedImages: map[string]int{"testns/labeled-app": 1}, // Should have 1 image from annotations
		},
		{
			name: "UseAnnotations: skips app when image-list annotation is missing",
			initialApps: []client.Object{
				&v1alpha1.Application{
					ObjectMeta: v1.ObjectMeta{
						Name:      "no-annotation-app",
						Namespace: "testns",
					},
					Spec: v1alpha1.ApplicationSpec{
						Source: &v1alpha1.ApplicationSource{
							RepoURL:        "https://github.com/example/repo.git",
							TargetRevision: "main",
							Path:           "kustomize",
						},
					},
					Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeKustomize},
				},
			},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{
							NamePattern:    "no-annotation-app",
							UseAnnotations: new(true),
						},
					},
				},
			},
			expectedKeys: []string{}, // App should be skipped due to missing annotation
		},
		{
			name: "UseAnnotations: skips app when image-list annotation is empty",
			initialApps: []client.Object{
				&v1alpha1.Application{
					ObjectMeta: v1.ObjectMeta{
						Name:      "empty-annotation-app",
						Namespace: "testns",
						Annotations: map[string]string{
							ImageUpdaterAnnotation: "", // Empty annotation
						},
					},
					Spec: v1alpha1.ApplicationSpec{
						Source: &v1alpha1.ApplicationSource{
							RepoURL:        "https://github.com/example/repo.git",
							TargetRevision: "main",
							Path:           "kustomize",
						},
					},
					Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeKustomize},
				},
			},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{
							NamePattern:    "empty-annotation-app",
							UseAnnotations: new(true),
						},
					},
				},
			},
			expectedKeys: []string{}, // App should be skipped due to empty annotation
		},
		{
			name: "UseAnnotations: skips app when force-update annotation has invalid value",
			initialApps: []client.Object{
				&v1alpha1.Application{
					ObjectMeta: v1.ObjectMeta{
						Name:      "invalid-annotation-app",
						Namespace: "testns",
						Annotations: map[string]string{
							ImageUpdaterAnnotation:                         "web=nginx:1.21",
							ImageUpdaterAnnotationPrefix + "/force-update": "invalid-boolean",
						},
					},
					Spec: v1alpha1.ApplicationSpec{
						Source: &v1alpha1.ApplicationSource{
							RepoURL:        "https://github.com/example/repo.git",
							TargetRevision: "main",
							Path:           "kustomize",
						},
					},
					Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeKustomize},
				},
			},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{
							NamePattern:    "invalid-annotation-app",
							UseAnnotations: new(true),
						},
					},
				},
			},
			expectedKeys: []string{}, // App should be skipped due to invalid annotation
		},
		{
			name: "UseAnnotations: skips app when both helm and kustomize manifest targets configured",
			initialApps: []client.Object{
				&v1alpha1.Application{
					ObjectMeta: v1.ObjectMeta{
						Name:      "conflict-manifest-app",
						Namespace: "testns",
						Annotations: map[string]string{
							ImageUpdaterAnnotation:                                     "web=nginx:1.21",
							ImageUpdaterAnnotationPrefix + "/web.helm.image-name":      "image.repository",
							ImageUpdaterAnnotationPrefix + "/web.kustomize.image-name": "nginx",
						},
					},
					Spec: v1alpha1.ApplicationSpec{
						Source: &v1alpha1.ApplicationSource{
							RepoURL:        "https://github.com/example/repo.git",
							TargetRevision: "main",
							Path:           "kustomize",
						},
					},
					Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeKustomize},
				},
			},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{
							NamePattern:    "conflict-manifest-app",
							UseAnnotations: new(true),
						},
					},
				},
			},
			expectedKeys: []string{}, // App should be skipped due to conflicting manifest targets
		},
		{
			name: "UseAnnotations: uses CR settings when UseAnnotations is false",
			initialApps: []client.Object{
				&v1alpha1.Application{
					ObjectMeta: v1.ObjectMeta{
						Name:      "cr-config-app",
						Namespace: "testns",
						Annotations: map[string]string{
							ImageUpdaterAnnotation: "web=nginx:1.21", // Should be ignored
						},
					},
					Spec: v1alpha1.ApplicationSpec{
						Source: &v1alpha1.ApplicationSource{
							RepoURL:        "https://github.com/example/repo.git",
							TargetRevision: "main",
							Path:           "kustomize",
						},
					},
					Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeKustomize},
				},
			},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{
							NamePattern: "cr-config-app",
							Images: []api.ImageConfig{
								{Alias: "redis", ImageName: "redis:6"}, // Should be used
							},
							UseAnnotations: new(false), // Explicitly false
						},
					},
				},
			},
			expectedKeys:   []string{"testns/cr-config-app"},
			expectedImages: map[string]int{"testns/cr-config-app": 1}, // Should have 1 image from CR
		},
		{
			name: "UseAnnotations: uses CR settings when UseAnnotations is nil",
			initialApps: []client.Object{
				&v1alpha1.Application{
					ObjectMeta: v1.ObjectMeta{
						Name:      "nil-flag-app",
						Namespace: "testns",
						Annotations: map[string]string{
							ImageUpdaterAnnotation: "web=nginx:1.21", // Should be ignored
						},
					},
					Spec: v1alpha1.ApplicationSpec{
						Source: &v1alpha1.ApplicationSource{
							RepoURL:        "https://github.com/example/repo.git",
							TargetRevision: "main",
							Path:           "kustomize",
						},
					},
					Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeKustomize},
				},
			},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{
							NamePattern: "nil-flag-app",
							Images: []api.ImageConfig{
								{Alias: "postgres", ImageName: "postgres:14"}, // Should be used
							},
							// UseAnnotations is nil (not set)
						},
					},
				},
			},
			expectedKeys:   []string{"testns/nil-flag-app"},
			expectedImages: map[string]int{"testns/nil-flag-app": 1}, // Should have 1 image from CR
		},
		{
			name: "UseAnnotations: reads application-wide update settings from annotations",
			initialApps: []client.Object{
				&v1alpha1.Application{
					ObjectMeta: v1.ObjectMeta{
						Name:      "app-wide-settings-app",
						Namespace: "testns",
						Annotations: map[string]string{
							ImageUpdaterAnnotation:                            "web=nginx:1.21",
							ImageUpdaterAnnotationPrefix + "/update-strategy": "digest",
							ImageUpdaterAnnotationPrefix + "/force-update":    "true",
							ImageUpdaterAnnotationPrefix + "/allow-tags":      "v1.*",
							ImageUpdaterAnnotationPrefix + "/ignore-tags":     "dev,test",
							ImageUpdaterAnnotationPrefix + "/pull-secret":     "my-secret",
						},
					},
					Spec: v1alpha1.ApplicationSpec{
						Source: &v1alpha1.ApplicationSource{
							RepoURL:        "https://github.com/example/repo.git",
							TargetRevision: "main",
							Path:           "kustomize",
						},
					},
					Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeKustomize},
				},
			},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					CommonUpdateSettings: &api.CommonUpdateSettings{
						UpdateStrategy: new("semver"), // Should be ignored
					},
					ApplicationRefs: []api.ApplicationRef{
						{
							NamePattern: "app-wide-settings-app",
							CommonUpdateSettings: &api.CommonUpdateSettings{
								UpdateStrategy: new("latest"), // Should be ignored
							},
							UseAnnotations: new(true),
						},
					},
				},
			},
			expectedKeys: []string{"testns/app-wide-settings-app"},
		},
		{
			name: "UseAnnotations: reads write-back config from annotations",
			initialApps: []client.Object{
				&v1alpha1.Application{
					ObjectMeta: v1.ObjectMeta{
						Name:      "wbc-annotation-app",
						Namespace: "testns",
						Annotations: map[string]string{
							ImageUpdaterAnnotation:    "web=nginx:1.21",
							WriteBackMethodAnnotation: "git",
							WriteBackTargetAnnotation: "helmvalues:./values.yaml",
							GitBranchAnnotation:       "main:feature-branch",
							GitRepositoryAnnotation:   "https://github.com/example/repo.git",
						},
					},
					Spec: v1alpha1.ApplicationSpec{
						Source: &v1alpha1.ApplicationSource{
							RepoURL:        "https://github.com/example/repo.git",
							TargetRevision: "main",
							Path:           "helm",
						},
					},
					Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeHelm},
				},
			},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					WriteBackConfig: &api.WriteBackConfig{
						Method: new("argocd"), // Should be ignored
					},
					ApplicationRefs: []api.ApplicationRef{
						{
							NamePattern: "wbc-annotation-app",
							WriteBackConfig: &api.WriteBackConfig{
								Method: new("argocd"), // Should be ignored
							},
							UseAnnotations: new(true),
						},
					},
				},
			},
			expectedKeys: []string{"testns/wbc-annotation-app"},
		},
		{
			// No imagesVerification configured at any level:
			// mergeImagesVerification(nil,nil) returns nil → newImageFromImagesVerification
			// exits early → EnableVerification=false → image proceeds normally.
			name:        "no imagesVerification at any level: image proceeds without verification",
			initialApps: []client.Object{appProd},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{NamePattern: "app-prod", Images: []api.ImageConfig{{Alias: "nginx", ImageName: "nginx:1.0"}}},
					},
				},
			},
			expectedKeys: []string{"testns/app-prod"},
		},
		{
			// Same through the UseAnnotations path: no imagesVerification anywhere → app returned.
			name: "UseAnnotations, no imagesVerification: image proceeds without verification",
			initialApps: []client.Object{
				&v1alpha1.Application{
					ObjectMeta: v1.ObjectMeta{
						Name:      "verify-ann-app",
						Namespace: "testns",
						Annotations: map[string]string{
							ImageUpdaterAnnotation: "nginx=nginx:1.21",
						},
					},
					Spec: v1alpha1.ApplicationSpec{
						Source: &v1alpha1.ApplicationSource{
							Kustomize: &v1alpha1.ApplicationSourceKustomize{},
						},
					},
					Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeKustomize},
				},
			},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{NamePattern: "verify-ann-app", UseAnnotations: new(true)},
					},
				},
			},
			expectedKeys: []string{"testns/verify-ann-app"},
		},
		{
			// applicationRef.ImagesVerification (app level) must be honored when
			// UseAnnotations is true: mergedImagesVerification = applicationRef.ImagesVerification
			// directly, so a valid app-level cosign key should result in a verified image.
			// See custom verification below for the actual EnableVerification/CosignKey assertions.
			name: "UseAnnotations: app-level ImagesVerification is applied successfully",
			initialApps: []client.Object{
				&v1alpha1.Application{
					ObjectMeta: v1.ObjectMeta{
						Name:      "verify-app-level-app",
						Namespace: "testns",
						Annotations: map[string]string{
							ImageUpdaterAnnotation: "web=ghcr.io/org/app:1.0",
						},
					},
					Spec: v1alpha1.ApplicationSpec{
						Source: &v1alpha1.ApplicationSource{
							Kustomize: &v1alpha1.ApplicationSourceKustomize{},
						},
					},
					Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeKustomize},
				},
			},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ApplicationRefs: []api.ApplicationRef{
						{
							NamePattern:    "verify-app-level-app",
							UseAnnotations: new(true),
							ImagesVerification: &api.ImagesVerification{
								CosignKey: &api.SecretRef{SecretName: "app-cosign-secret", Key: "cosign.pub"},
							},
						},
					},
				},
			},
			secrets: []runtime.Object{
				&v1core.Secret{
					ObjectMeta: v1.ObjectMeta{Namespace: "testns", Name: "app-cosign-secret"},
					Data:       map[string][]byte{"cosign.pub": []byte(fakeCosignPEM)},
				},
			},
			expectedKeys:   []string{"testns/verify-app-level-app"},
			expectedImages: map[string]int{"testns/verify-app-level-app": 1},
		},
		{
			// A global (CR-level) ImagesVerification block must be completely ignored
			// when UseAnnotations is true and the applicationRef itself sets no
			// ImagesVerification: mergedImagesVerification = applicationRef.ImagesVerification
			// (nil here), it is never merged with cr.Spec.ImagesVerification. Even though
			// the global cosign key is valid, the image must proceed unverified.
			// See custom verification below for the actual EnableVerification/Verify assertions.
			name: "UseAnnotations: global ImagesVerification is ignored at app level",
			initialApps: []client.Object{
				&v1alpha1.Application{
					ObjectMeta: v1.ObjectMeta{
						Name:      "verify-ignore-global-app",
						Namespace: "testns",
						Annotations: map[string]string{
							ImageUpdaterAnnotation: "web=ghcr.io/org/app:1.0",
						},
					},
					Spec: v1alpha1.ApplicationSpec{
						Source: &v1alpha1.ApplicationSource{
							Kustomize: &v1alpha1.ApplicationSourceKustomize{},
						},
					},
					Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeKustomize},
				},
			},
			imageUpdaterCR: &api.ImageUpdater{
				ObjectMeta: v1.ObjectMeta{Name: "test-updater", Namespace: "testns"},
				Spec: api.ImageUpdaterSpec{
					ImagesVerification: &api.ImagesVerification{
						CosignKey: &api.SecretRef{SecretName: "global-cosign-secret", Key: "cosign.pub"},
					},
					ApplicationRefs: []api.ApplicationRef{
						{
							NamePattern:    "verify-ignore-global-app",
							UseAnnotations: new(true),
							// ImagesVerification intentionally unset at app level
						},
					},
				},
			},
			secrets: []runtime.Object{
				&v1core.Secret{
					ObjectMeta: v1.ObjectMeta{Namespace: "testns", Name: "global-cosign-secret"},
					Data:       map[string][]byte{"cosign.pub": []byte(fakeCosignPEM)},
				},
			},
			expectedKeys:   []string{"testns/verify-ignore-global-app"},
			expectedImages: map[string]int{"testns/verify-ignore-global-app": 1},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup
			ctx := context.Background()
			client, err := newTestK8sClient(tc.initialApps...)
			require.NoError(t, err)
			kubeClient := kube.ImageUpdaterKubernetesClient{
				KubeClient: &registryKube.KubernetesClient{
					Clientset: fake.NewFakeClientsetWithResources(tc.secrets...),
					Context:   ctx,
				},
			}
			// Execute
			appsForUpdate, err := FilterApplicationsForUpdate(ctx, client, &kubeClient, nil, tc.imageUpdaterCR, nil)

			// Assert
			if tc.expectError {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)

			if tc.expectNilResult {
				assert.Nil(t, appsForUpdate)
				return
			}

			require.NotNil(t, appsForUpdate)
			assert.Len(t, appsForUpdate, len(tc.expectedKeys), "The number of applications to update should match")

			for _, key := range tc.expectedKeys {
				assert.Contains(t, appsForUpdate, key)
				if count, ok := tc.expectedImages[key]; ok {
					assert.Len(t, appsForUpdate[key].Images, count, "The number of images for app %s should match the most specific rule", key)
				}
			}

			// Custom verification for per-image settings override test
			if tc.name == "UseAnnotations: per-image settings override application-wide settings" {
				appKey := "testns/priority-test-app"
				require.Contains(t, appsForUpdate, appKey)
				images := appsForUpdate[appKey].Images
				require.Len(t, images, 2)

				// Find the "web" image - should have semver strategy (per-image override) and force-update true
				var webImage *Image
				var apiImage *Image
				for i := range images {
					if images[i].ImageAlias == "web" {
						webImage = images[i]
					} else if images[i].ImageAlias == "api" {
						apiImage = images[i]
					}
				}
				require.NotNil(t, webImage, "web image should be found")
				require.NotNil(t, apiImage, "api image should be found")

				// Verify web image has per-image settings (semver, force-update true)
				assert.Equal(t, image.StrategySemVer, webImage.UpdateStrategy, "web image should have semver strategy from per-image annotation")
				assert.True(t, webImage.ForceUpdate, "web image should have force-update true from per-image annotation")

				// Verify api image has application-wide settings (latest) and per-image allow-tags
				// Note: "latest" strategy is renamed to "newest-build" internally
				assert.Equal(t, image.StrategyNewestBuild, apiImage.UpdateStrategy, "api image should have latest strategy from application-wide annotation")
				assert.False(t, apiImage.ForceUpdate, "api image should have force-update false from application-wide annotation")
				assert.Equal(t, "v2.*", apiImage.AllowTags, "api image should have allow-tags v2.* from per-image annotation")
			}

			// Custom verification for annotated-app test - verify web image has semver (per-image override)
			if tc.name == "UseAnnotations: reads from annotations and ignores CR settings" {
				appKey := "testns/annotated-app"
				require.Contains(t, appsForUpdate, appKey)
				images := appsForUpdate[appKey].Images
				require.Len(t, images, 2)

				// Find the "web" image - should have semver strategy (per-image override of application-wide "latest")
				var webImage *Image
				for i := range images {
					if images[i].ImageAlias == "web" {
						webImage = images[i]
						break
					}
				}
				require.NotNil(t, webImage, "web image should be found")
				assert.Equal(t, image.StrategySemVer, webImage.UpdateStrategy, "web image should have semver strategy from per-image annotation, overriding application-wide latest")
			}

			// Custom verification that app-level ImagesVerification (set on the
			// applicationRef) is actually applied when UseAnnotations is true.
			if tc.name == "UseAnnotations: app-level ImagesVerification is applied successfully" {
				appKey := "testns/verify-app-level-app"
				require.Contains(t, appsForUpdate, appKey)
				images := appsForUpdate[appKey].Images
				require.Len(t, images, 1)
				assert.True(t, images[0].EnableVerification, "app-level ImagesVerification should enable verification")
				require.NotNil(t, images[0].Verify, "Verify should be populated from app-level cosign key")
				assert.Equal(t, fakeCosignPEM, images[0].Verify.CosignKey, "cosign key should be fetched from the app-level secret")
			}

			// Custom verification that a global (CR-level) ImagesVerification block is
			// ignored at the app level when UseAnnotations is true and the applicationRef
			// itself does not set ImagesVerification.
			if tc.name == "UseAnnotations: global ImagesVerification is ignored at app level" {
				appKey := "testns/verify-ignore-global-app"
				require.Contains(t, appsForUpdate, appKey)
				images := appsForUpdate[appKey].Images
				require.Len(t, images, 1)
				assert.False(t, images[0].EnableVerification, "global ImagesVerification must not leak into an app-level rule that sets none")
				assert.Nil(t, images[0].Verify, "Verify should remain unset since global config is ignored under UseAnnotations")
			}
		})
	}
}

// strictNamespaceClient wraps a client.Client to enforce strict namespace filtering.
// When InNamespace("") is used (empty namespace), it returns empty results instead of
// all namespaces, matching real Kubernetes API behavior.
type strictNamespaceClient struct {
	client.Client
}

// Assisted-by: Claude AI
// List intercepts List operations to enforce strict namespace filtering.
// If InNamespace("") is used, it returns empty results.
func (c *strictNamespaceClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	// Extract namespace from list options
	listOpts := &client.ListOptions{}
	for _, opt := range opts {
		opt.ApplyToList(listOpts)
	}

	// If namespace is empty, return empty results (matching real Kubernetes behavior)
	// This ensures tests fail when ObjectMeta.Namespace is not set on ImageUpdater CRs
	if listOpts.Namespace == "" {
		// Set items to empty slice by using type assertion
		// For ApplicationList, we can directly set Items to empty
		if appList, ok := list.(*v1alpha1.ApplicationList); ok {
			appList.Items = []v1alpha1.Application{}
			appList.ListMeta = v1.ListMeta{}
			return nil
		}
		// For other list types, we could use reflection, but since we primarily test
		// with ApplicationList, this explicit handling is sufficient.
		// If other types are needed, we can extend this.
	}

	// Delegate to underlying client for non-empty namespaces
	return c.Client.List(ctx, list, opts...)
}

// Helper function to create a new fake client for tests
// The client enforces strict namespace filtering: empty namespace returns empty results.
func newTestK8sClient(initObjs ...client.Object) (*ArgoCDK8sClient, error) {
	// Register the Argo CD Application scheme so the fake client knows about it
	scheme := runtime.NewScheme()
	err := v1alpha1.AddToScheme(scheme)
	if err != nil {
		return nil, fmt.Errorf("failed to add argocd scheme: %w", err)
	}

	// Create a fake client builder and add any initial objects
	builder := ctrlFake.NewClientBuilder().WithScheme(scheme)
	if len(initObjs) > 0 {
		builder.WithObjects(initObjs...)
	}

	// Build the fake client
	fakeClient := builder.Build()

	// Wrap with strict namespace client to enforce proper namespace filtering
	strictClient := &strictNamespaceClient{Client: fakeClient}

	// Use constructor to create the k8sClient instance
	return &ArgoCDK8sClient{
		strictClient,
	}, nil
}

// String returns a string representation of the application type
func (a ApplicationType) String() string {
	switch a {
	case ApplicationTypeKustomize:
		return "Kustomize"
	case ApplicationTypeHelm:
		return "Helm"
	case ApplicationTypePlugin:
		return "Plugin"
	case ApplicationTypeUnsupported:
		return "Unsupported"
	default:
		return "Unknown"
	}
}

func Test_countPullRequestProviders(t *testing.T) {
	tests := []struct {
		name     string
		pr       *api.PullRequest
		expected int
	}{
		{
			name:     "no providers",
			pr:       &api.PullRequest{},
			expected: 0,
		},
		{
			name:     "only GitHub",
			pr:       &api.PullRequest{GitHub: &api.PullRequestGitHub{}},
			expected: 1,
		},
		{
			name:     "only GitLab",
			pr:       &api.PullRequest{GitLab: &api.PullRequestGitLab{}},
			expected: 1,
		},
		{
			name:     "both GitHub and GitLab",
			pr:       &api.PullRequest{GitHub: &api.PullRequestGitHub{}, GitLab: &api.PullRequestGitLab{}},
			expected: 2,
		},
		{
			name:     "only Azure DevOps",
			pr:       &api.PullRequest{AzureDevOps: &api.PullRequestAzureDevOps{}},
			expected: 1,
		},
		{
			name:     "only Gitea",
			pr:       &api.PullRequest{Gitea: &api.PullRequestGitea{}},
			expected: 1,
		},
		{
			name:     "all providers",
			pr:       &api.PullRequest{GitHub: &api.PullRequestGitHub{}, GitLab: &api.PullRequestGitLab{}, AzureDevOps: &api.PullRequestAzureDevOps{}, Gitea: &api.PullRequestGitea{}},
			expected: 4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, countPullRequestProviders(tt.pr))
		})
	}
}

func strPtr(s string) *string {
	return &s
}

// helmSourceTestApp returns a multi-source application with the given sources.
// SourceTypes is set to match so that getApplicationType behaves as it would for
// a live application.
func helmSourceTestApp(sources v1alpha1.ApplicationSources, types ...v1alpha1.ApplicationSourceType) *v1alpha1.Application {
	return &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "test-app", Namespace: "testns"},
		Spec:       v1alpha1.ApplicationSpec{Sources: sources},
		Status:     v1alpha1.ApplicationStatus{SourceTypes: types},
	}
}

func helmParams(name, tag string) *v1alpha1.ApplicationSourceHelm {
	return &v1alpha1.ApplicationSourceHelm{Parameters: []v1alpha1.HelmParameter{
		{Name: "image.repository", Value: name},
		{Name: "image.tag", Value: tag},
	}}
}

func Test_HelmSourceSelection(t *testing.T) {
	ctx := context.Background()
	newTarget := func(index int, chart string) *Image {
		return &Image{HelmSourceIndex: index, HelmChartName: chart, HelmImageName: "image.repository", HelmImageTag: "image.tag"}
	}

	t.Run("GetHelmImage reads from the source selected by SourceIndex", func(t *testing.T) {
		app := helmSourceTestApp(v1alpha1.ApplicationSources{
			{Chart: "podinfo", Helm: helmParams("a/img", "1")},
			{Chart: "podinfo", Helm: helmParams("b/img", "2")},
		}, v1alpha1.ApplicationSourceTypeHelm, v1alpha1.ApplicationSourceTypeHelm)

		got, err := GetHelmImage(ctx, app, nil, newTarget(1, ""))
		require.NoError(t, err)
		assert.Equal(t, "b/img:2", got)

		got, err = GetHelmImage(ctx, app, nil, newTarget(0, ""))
		require.NoError(t, err)
		assert.Equal(t, "a/img:1", got)
	})

	t.Run("GetHelmImage reads from the source selected by ChartName", func(t *testing.T) {
		app := helmSourceTestApp(v1alpha1.ApplicationSources{
			{Chart: "first", Helm: helmParams("a/img", "1")},
			{Chart: "second", Helm: helmParams("b/img", "2")},
		}, v1alpha1.ApplicationSourceTypeHelm, v1alpha1.ApplicationSourceTypeHelm)

		got, err := GetHelmImage(ctx, app, nil, newTarget(-1, "second"))
		require.NoError(t, err)
		assert.Equal(t, "b/img:2", got)
	})

	t.Run("read and write agree when the selected source already has the new image", func(t *testing.T) {
		app := helmSourceTestApp(v1alpha1.ApplicationSources{
			{Chart: "podinfo", Helm: helmParams("a/img", "1")},
			{Chart: "podinfo", Helm: helmParams("a/img", "2")},
		}, v1alpha1.ApplicationSourceTypeHelm, v1alpha1.ApplicationSourceTypeHelm)
		target := newTarget(1, "")

		current, err := getAppImage(ctx, app, nil, target)
		require.NoError(t, err)
		assert.Equal(t, "a/img:2", current)

		require.NoError(t, setAppImage(ctx, app, image.NewFromIdentifier("a/img:3"), nil, target))
		assert.Equal(t, "1", getHelmParam(app.Spec.Sources[0].Helm.Parameters, "image.tag").Value, "source 0 must be untouched")
		assert.Equal(t, "3", getHelmParam(app.Spec.Sources[1].Helm.Parameters, "image.tag").Value)
	})

	t.Run("Helm selector works when a Kustomize source comes first", func(t *testing.T) {
		app := helmSourceTestApp(v1alpha1.ApplicationSources{
			{Path: "overlay", Kustomize: &v1alpha1.ApplicationSourceKustomize{}},
			{Chart: "podinfo", Helm: helmParams("b/img", "2")},
		}, v1alpha1.ApplicationSourceTypeKustomize, v1alpha1.ApplicationSourceTypeHelm)
		target := newTarget(1, "")

		current, err := getAppImage(ctx, app, nil, target)
		require.NoError(t, err)
		assert.Equal(t, "b/img:2", current)

		require.NoError(t, setAppImage(ctx, app, image.NewFromIdentifier("b/img:3"), nil, target))
		assert.Equal(t, "3", getHelmParam(app.Spec.Sources[1].Helm.Parameters, "image.tag").Value)
		assert.Empty(t, app.Spec.Sources[0].Kustomize.Images, "Kustomize source must be untouched")
	})

	t.Run("images without a selector keep the application type of a mixed app", func(t *testing.T) {
		app := helmSourceTestApp(v1alpha1.ApplicationSources{
			{Path: "overlay", Kustomize: &v1alpha1.ApplicationSourceKustomize{}},
			{Chart: "podinfo", Helm: helmParams("b/img", "2")},
		}, v1alpha1.ApplicationSourceTypeKustomize, v1alpha1.ApplicationSourceTypeHelm)

		assert.Equal(t, ApplicationTypeKustomize, getImageApplicationType(app, nil, newTarget(-1, "")))
		assert.Equal(t, ApplicationTypeHelm, getImageApplicationType(app, nil, newTarget(1, "")))
		assert.Equal(t, ApplicationTypeHelm, getImageApplicationType(app, nil, newTarget(-1, "podinfo")))
	})

	t.Run("SourceIndex accepts a Git-hosted Helm source without a chart", func(t *testing.T) {
		app := helmSourceTestApp(v1alpha1.ApplicationSources{
			{RepoURL: "https://example.com/manifests.git", Path: "k8s/"},
			{RepoURL: "https://example.com/chart.git", Path: "chart/", Helm: helmParams("b/img", "2")},
		}, v1alpha1.ApplicationSourceTypeDirectory, v1alpha1.ApplicationSourceTypeHelm)

		require.NoError(t, setAppImage(ctx, app, image.NewFromIdentifier("b/img:3"), nil, newTarget(1, "")))
		assert.Equal(t, "3", getHelmParam(app.Spec.Sources[1].Helm.Parameters, "image.tag").Value)
	})

	t.Run("ChartName matching more than one source is an error", func(t *testing.T) {
		app := helmSourceTestApp(v1alpha1.ApplicationSources{
			{Chart: "podinfo", Helm: helmParams("a/img", "1")},
			{Chart: "podinfo", Helm: helmParams("b/img", "2")},
		}, v1alpha1.ApplicationSourceTypeHelm, v1alpha1.ApplicationSourceTypeHelm)

		_, err := GetHelmImage(ctx, app, nil, newTarget(-1, "podinfo"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "use sourceIndex")

		err = SetHelmImage(ctx, app, image.NewFromIdentifier("a/img:3"), nil, newTarget(-1, "podinfo"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "use sourceIndex")
		assert.Equal(t, "1", getHelmParam(app.Spec.Sources[0].Helm.Parameters, "image.tag").Value, "nothing may be written on error")
	})

	t.Run("read path reports out-of-range and non-Helm sources", func(t *testing.T) {
		app := helmSourceTestApp(v1alpha1.ApplicationSources{
			{RepoURL: "https://example.com/manifests.git", Path: "k8s/"},
			{Chart: "podinfo", Helm: helmParams("b/img", "2")},
		}, v1alpha1.ApplicationSourceTypeDirectory, v1alpha1.ApplicationSourceTypeHelm)

		_, err := GetHelmImage(ctx, app, nil, newTarget(5, ""))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "out of range")

		_, err = GetHelmImage(ctx, app, nil, newTarget(0, ""))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a Helm source")

		_, err = GetHelmImage(ctx, app, nil, newTarget(-1, "missing"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no Helm source with chart name")
	})

	t.Run("write-back refuses images that select different sources", func(t *testing.T) {
		app := helmSourceTestApp(v1alpha1.ApplicationSources{
			{Chart: "podinfo", Helm: helmParams("a/img", "1")},
			{Chart: "podinfo", Helm: helmParams("b/img", "2")},
		}, v1alpha1.ApplicationSourceTypeHelm, v1alpha1.ApplicationSourceTypeHelm)
		a, b := newTarget(0, ""), newTarget(1, "")
		a.ContainerImage = image.NewFromIdentifier("a/img:1")
		b.ContainerImage = image.NewFromIdentifier("b/img:2")
		a.ImageAlias, b.ImageAlias = "a", "b"

		_, err := marshalParamsOverride(ctx, &ApplicationImages{Application: *app, WriteBackConfig: &WriteBackConfig{Method: WriteBackGit}, Images: ImageList{a, b}}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different sources")

		// An image without a selector resolves to the default source, so it counts too.
		a.HelmSourceIndex = -1
		_, err = marshalParamsOverride(ctx, &ApplicationImages{Application: *app, WriteBackConfig: &WriteBackConfig{Method: WriteBackGit}, Images: ImageList{a, b}}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "different sources")

		// All images on the same selected source is fine.
		a.HelmSourceIndex = 1
		_, err = marshalParamsOverride(ctx, &ApplicationImages{Application: *app, WriteBackConfig: &WriteBackConfig{Method: WriteBackGit}, Images: ImageList{a, b}}, nil)
		require.NoError(t, err)
	})
}

func Test_newWBCFromSettingsAndImages_multiSourceHelm(t *testing.T) {
	newApp := func(sources ...v1alpha1.ApplicationSource) *v1alpha1.Application {
		types := make([]v1alpha1.ApplicationSourceType, len(sources))
		for i := range types {
			types[i] = v1alpha1.ApplicationSourceTypeHelm
		}
		return &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "my-app", Namespace: "argocd-test"},
			Spec:       v1alpha1.ApplicationSpec{Sources: sources},
			Status:     v1alpha1.ApplicationStatus{SourceTypes: types},
		}
	}
	kubeClient := &kube.ImageUpdaterKubernetesClient{
		KubeClient: &registryKube.KubernetesClient{Clientset: fake.NewFakeKubeClient(), Namespace: "argocd"},
	}
	gitSettings := func() *api.WriteBackConfig { return &api.WriteBackConfig{Method: new("git")} }
	imageWith := func(alias string, index *int32, chart *string) api.ImageConfig {
		ic := api.ImageConfig{Alias: alias, ImageName: "x/" + alias}
		if index != nil || chart != nil {
			ic.ManifestTarget = &api.ManifestTarget{Helm: &api.HelmTarget{SourceIndex: index, ChartName: chart}}
		}
		return ic
	}
	gitA := v1alpha1.ApplicationSource{RepoURL: "https://example.com/a.git", Path: "a/", Helm: &v1alpha1.ApplicationSourceHelm{}}
	gitB := v1alpha1.ApplicationSource{RepoURL: "https://example.com/b.git", Path: "b/", Helm: &v1alpha1.ApplicationSourceHelm{}}

	t.Run("git write-back is routed to the selected source", func(t *testing.T) {
		app := newApp(gitA, gitB)
		images := []api.ImageConfig{imageWith("one", new(int32(1)), nil), imageWith("two", new(int32(1)), nil)}

		wbc, err := newWBCFromSettingsAndImages(context.Background(), app, kubeClient, nil, gitSettings(), images)
		require.NoError(t, err)
		assert.Equal(t, "https://example.com/b.git", wbc.GitRepo)
		assert.Equal(t, "b/.argocd-source-argocd-test_my-app.yaml", wbc.Target)
	})

	t.Run("without selectors git write-back keeps using the default source", func(t *testing.T) {
		app := newApp(gitA, gitB)
		images := []api.ImageConfig{imageWith("one", nil, nil)}

		wbc, err := newWBCFromSettingsAndImages(context.Background(), app, kubeClient, nil, gitSettings(), images)
		require.NoError(t, err)
		assert.Equal(t, "https://example.com/a.git", wbc.GitRepo)
		assert.Equal(t, "a/.argocd-source-argocd-test_my-app.yaml", wbc.Target)
	})

	t.Run("git write-back rejects images that resolve to different sources", func(t *testing.T) {
		app := newApp(gitA, gitB)
		for name, images := range map[string][]api.ImageConfig{
			"two explicit sources":               {imageWith("one", new(int32(0)), nil), imageWith("two", new(int32(1)), nil)},
			"default source and explicit source": {imageWith("one", nil, nil), imageWith("two", new(int32(1)), nil)},
		} {
			_, err := newWBCFromSettingsAndImages(context.Background(), app, kubeClient, nil, gitSettings(), images)
			require.Error(t, err, name)
			assert.Contains(t, err.Error(), "different sources", name)
		}
	})

	t.Run("argocd write-back lets every image use its own source", func(t *testing.T) {
		app := newApp(gitA, gitB)
		images := []api.ImageConfig{imageWith("one", nil, nil), imageWith("two", new(int32(1)), nil)}

		wbc, err := newWBCFromSettingsAndImages(context.Background(), app, kubeClient, nil, &api.WriteBackConfig{}, images)
		require.NoError(t, err)
		assert.Equal(t, WriteBackApplication, wbc.Method)
	})

	t.Run("git write-back needs an explicit repository for a chart source", func(t *testing.T) {
		chart := v1alpha1.ApplicationSource{RepoURL: "https://charts.example.com", Chart: "podinfo", Helm: &v1alpha1.ApplicationSourceHelm{}}
		app := newApp(gitA, chart)
		images := []api.ImageConfig{imageWith("one", new(int32(1)), nil)}

		_, err := newWBCFromSettingsAndImages(context.Background(), app, kubeClient, nil, gitSettings(), images)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no Git repository")

		settings := gitSettings()
		settings.GitConfig = &api.GitConfig{Repository: new("https://example.com/values.git")}
		wbc, err := newWBCFromSettingsAndImages(context.Background(), app, kubeClient, nil, settings, images)
		require.NoError(t, err)
		assert.Equal(t, "https://example.com/values.git", wbc.GitRepo)
	})

	t.Run("invalid selector is reported", func(t *testing.T) {
		app := newApp(gitA, gitB)
		_, err := newWBCFromSettingsAndImages(context.Background(), app, kubeClient, nil, gitSettings(), []api.ImageConfig{imageWith("one", new(int32(7)), nil)})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "out of range")
	})
}
