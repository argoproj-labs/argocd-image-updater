package argocd

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	yaml "sigs.k8s.io/yaml/goyaml.v3"

	iuapi "github.com/argoproj-labs/argocd-image-updater/api/v1alpha1"
	"github.com/argoproj-labs/argocd-image-updater/ext/git"
	gitmock "github.com/argoproj-labs/argocd-image-updater/ext/git/mocks"
	argomock "github.com/argoproj-labs/argocd-image-updater/pkg/argocd/mocks"
	"github.com/argoproj-labs/argocd-image-updater/pkg/kube"
	"github.com/argoproj-labs/argocd-image-updater/registry-scanner/pkg/image"
	registryKube "github.com/argoproj-labs/argocd-image-updater/registry-scanner/pkg/kube"
	"github.com/argoproj-labs/argocd-image-updater/registry-scanner/pkg/registry"
	regmock "github.com/argoproj-labs/argocd-image-updater/registry-scanner/pkg/registry/mocks"
	"github.com/argoproj-labs/argocd-image-updater/registry-scanner/pkg/tag"
	"github.com/argoproj-labs/argocd-image-updater/test/fake"
	"github.com/argoproj-labs/argocd-image-updater/test/fixture"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient/application"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/db"
	"github.com/argoproj/argo-cd/v3/util/settings"
	distribution "github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/manifest/ocischema"
	"github.com/distribution/distribution/v3/manifest/schema2"
	"github.com/distribution/distribution/v3/registry/api/errcode"
	godigest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

func newTestArgoDB(clientset kubernetes.Interface, namespace string) db.ArgoDB {
	settingsMgr := settings.NewSettingsManager(context.Background(), clientset, namespace)
	return db.NewDB(namespace, settingsMgr, clientset)
}

func Test_UpdateApplication(t *testing.T) {
	t.Run("Test kustomize w/ multiple images w/ different registry w/ different tags", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.2", "1.0.3"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		imageList := ImageList{
			NewImage(image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1")),
			NewImage(image.NewFromIdentifier("foobar=gcr.io/jannfis/barbar:>=1.0.1")),
		}

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"jannfis/foobar:1.0.1",
								"jannfis/barbar:1.0.1",
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"gcr.io/jannfis/foobar:1.0.1",
							"gcr.io/jannfis/barbar:1.0.1",
						},
					},
				},
			},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
			Images: imageList,
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, v1alpha1.KustomizeImage("gcr.io/jannfis/foobar:1.0.3"), appImages.Application.Spec.Source.Kustomize.Images[0])
		assert.Equal(t, v1alpha1.KustomizeImage("gcr.io/jannfis/barbar:1.0.3"), appImages.Application.Spec.Source.Kustomize.Images[1])
		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 2, res.NumImagesConsidered)
		assert.Equal(t, 2, res.NumImagesUpdated)
	})

	t.Run("Image whose manifest target does not match the application type is reported", func(t *testing.T) {
		// A per-image plugin target on a Helm application makes getAppImage route to
		// GetPluginImage, which rejects the non-plugin app. The image cannot be updated,
		// so the run must say so - skipping quietly leaves the image permanently stuck
		// with nothing in the logs and a clean error count.
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.2", "1.0.3"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		img := NewImage(image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1"))
		img.PluginEnvName = "IMAGE_NAME"
		img.PluginEnvTag = "IMAGE_TAG"

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{Name: "guestbook", Namespace: "guestbook"},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Helm: &v1alpha1.ApplicationSourceHelm{},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeHelm,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{"gcr.io/jannfis/foobar:1.0.1"},
					},
				},
			},
			WriteBackConfig: &WriteBackConfig{Method: WriteBackApplication},
			Images:          ImageList{img},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 0, res.NumImagesUpdated)
		assert.Equal(t, 1, res.NumErrors)
	})

	t.Run("Update app w/ GitHub App creds", func(t *testing.T) {
		ctx := context.Background()

		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.2", "1.0.3"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		secret := fixture.NewSecret("argocd-image-updater", "git-creds", map[string][]byte{
			"githubAppID":             []byte("12345678"),
			"githubAppInstallationID": []byte("87654321"),
			"githubAppPrivateKey":     []byte("foo"),
		})
		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeClientsetWithResources(secret),
			},
		}
		imageList := ImageList{
			NewImage(image.NewFromIdentifier("foo=gcr.io/jannfis/foobar:>=1.0.1")),
		}
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						RepoURL:        "https://example.com/example",
						TargetRevision: "main",
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"jannfis/foobar:1.0.1",
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"gcr.io/jannfis/foobar:1.0.1",
						},
					},
				},
			},
			Images: imageList,
			WriteBackConfig: &WriteBackConfig{
				Method:  WriteBackGit,
				GitRepo: "https://example.com/example",
				GetCreds: func(app *v1alpha1.Application) (git.Creds, error) {
					return getCredsFromSecret(ctx, &WriteBackConfig{}, "argocd-image-updater/git-creds", &kubeClient, "argocd-image-updater")
				},
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, v1alpha1.KustomizeImage("gcr.io/jannfis/foobar:1.0.3"), appImages.Application.Spec.Source.Kustomize.Images[0])
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		// configured githubApp creds will take effect and git client will catch the invalid GithubAppPrivateKey "foo":
		// "Could not update application spec: could not parse private key: invalid key: Key must be a PEM encoded PKCS1 or PKCS8 key"
		assert.Equal(t, 1, res.NumErrors)
	})

	t.Run("Test successful update", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.MatchedBy(func(s string) bool {
				return s == "jannfis/foobar"
			})).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1"}, nil)
			return &regMock, nil
		}

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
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
			},
			Images: ImageList{
				NewImage(image.NewFromIdentifier("jannfis/foobar:~1.0.0")),
			},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, &application.ApplicationUpdateSpecRequest{
			Name:         &appImages.Application.Name,
			AppNamespace: &appImages.Application.Namespace,
			Spec:         &appImages.Application.Spec,
		}, mock.MatchedBy(func(original *v1alpha1.ApplicationSpec) bool {
			// The baseline passed to UpdateSpec must be the spec as read,
			// before the new image was set on it.
			return original != nil && original != &appImages.Application.Spec &&
				reflect.DeepEqual(original.Source.Kustomize.Images, v1alpha1.KustomizeImages{"jannfis/foobar:1.0.0"})
		})).Return(nil, nil)

		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 1, res.NumImagesUpdated)
		assert.Equal(t, v1alpha1.KustomizeImages{"jannfis/foobar:1.0.1"}, appImages.Application.Spec.Source.Kustomize.Images)
		argoClient.AssertExpectations(t)
	})

	t.Run("Test successful update two images", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.MatchedBy(func(s string) bool {
				return s == "jannfis/foobar" || s == "jannfis/barbar"
			})).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"jannfis/foobar:1.0.0",
								"jannfis/barbar:1.0.0",
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"jannfis/foobar:1.0.0",
							"jannfis/barbar:1.0.0",
						},
					},
				},
			},
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("jannfis/foobar:~1.0.0")),
				NewImage(
					image.NewFromIdentifier("jannfis/barbar:~1.0.0")),
			},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 2, res.NumImagesConsidered)
		assert.Equal(t, 2, res.NumImagesUpdated)
	})

	t.Run("Test kustomize w/ different registry", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			assert.Equal(t, endpoint.RegistryPrefix, "quay.io")
			regMock.On("NewRepository", mock.Anything, mock.MatchedBy(func(s string) bool {
				return s == "jannfis/foobar"
			})).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		containerImg := image.NewFromIdentifier("foobar=quay.io/jannfis/foobar:~1.0.0")
		iuImg := NewImage(containerImg)
		iuImg.KustomizeImageName = "jannfis/foobar"
		iuImg.ForceUpdate = true

		imageList := ImageList{iuImg}

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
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
			},
			Images: imageList,
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 1, res.NumImagesUpdated)
	})

	t.Run("Test kustomize w/ different registry and org", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			assert.Equal(t, endpoint.RegistryPrefix, "quay.io")
			regMock.On("NewRepository", mock.Anything, mock.MatchedBy(func(s string) bool {
				return s == "someorg/foobar"
			})).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		containerImg := image.NewFromIdentifier("foobar=quay.io/someorg/foobar:~1.0.0")
		iuImg := NewImage(containerImg)
		iuImg.KustomizeImageName = "jannfis/foobar"
		iuImg.ForceUpdate = true

		imageList := ImageList{iuImg}
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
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
			},
			Images: imageList,
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 1, res.NumImagesUpdated)
	})

	t.Run("Test successful update when no tag is set in running workload", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"jannfis/foobar",
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"jannfis/foobar",
						},
					},
				},
			},
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("jannfis/foobar:1.0.x")),
			},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 1, res.NumImagesUpdated)
	})

	t.Run("Test successful update with credentials", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			assert.Equal(t, "myuser", username)
			assert.Equal(t, "mypass", password)
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeClientsetWithResources(fixture.NewSecret("guestbook", "bar", map[string][]byte{"creds": []byte("myuser:mypass")})),
			},
		}

		img := NewImage(image.NewFromIdentifier("dummy=jannfis/foobar:1.0.1"))
		img.PullSecret = "secret:guestbook/bar#creds"

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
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
			},
			Images: ImageList{img},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 1, res.NumImagesUpdated)
	})

	t.Run("Test cross-namespace secret reference is rejected", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeClientsetWithResources(fixture.NewSecret("other-ns", "bar", map[string][]byte{"creds": []byte("myuser:mypass")})),
			},
		}

		img := NewImage(image.NewFromIdentifier("dummy=jannfis/foobar:1.0.1"))
		img.PullSecret = "secret:other-ns/bar#creds"

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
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
			},
			Images: ImageList{img},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 1, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 0, res.NumImagesUpdated)
	})

	t.Run("Test cross-namespace pullsecret reference is rejected", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeClientsetWithResources(),
			},
		}

		img := NewImage(image.NewFromIdentifier("dummy=jannfis/foobar:1.0.1"))
		img.PullSecret = "pullsecret:other-ns/docker-pull-secret"

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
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
			},
			Images: ImageList{img},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 1, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 0, res.NumImagesUpdated)
	})

	// ErrCredentialsInvalid retry: first GetTags returns 401, refetch creds and retry, second GetTags succeeds.
	t.Run("ErrCredentialsInvalid retry succeeds", func(t *testing.T) {
		// Endpoint-level credentials + credsexpire so GetTags(..., usingEndpointCreds=true) can return
		// ErrCredentialsInvalid on 401. Per-image PullSecret sets usingEndpointCreds=false and skips that path.
		regConfig := `
registries:
- name: Docker Hub
  prefix: docker.io
  api_url: https://registry-1.docker.io
  defaultns: library
  credsexpire: 1s
  credentials: secret:foo/bar#creds
`
		regList, err := registry.ParseRegistryConfiguration(regConfig)
		require.NoError(t, err)
		require.NotEmpty(t, regList.Items)
		ctx := context.Background()
		err = registry.AddRegistryEndpointFromConfig(ctx, regList.Items[0])
		require.NoError(t, err)
		defer registry.RestoreDefaultRegistryConfiguration(ctx)

		authErr := errcode.Errors{errcode.ErrorCodeUnauthorized.WithMessage("unauthorized")}
		callCount := 0
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			callCount++
			if callCount == 1 {
				regMock.On("Tags", mock.Anything).Return([]string(nil), authErr)
			} else {
				regMock.On("Tags", mock.Anything).Return([]string{"1.0.1"}, nil)
			}
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeClientsetWithResources(fixture.NewSecret("foo", "bar", map[string][]byte{"creds": []byte("myuser:mypass")})),
			},
		}

		// Use docker.io prefix so GetRegistryEndpoint uses our config with CredsExpire
		img := NewImage(image.NewFromIdentifier("dummy=docker.io/jannfis/foobar:1.0.0"))
		img.UpdateStrategy = image.StrategySemVer

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"docker.io/jannfis/foobar:1.0.0",
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"docker.io/jannfis/foobar:1.0.0",
						},
					},
				},
			},
			Images: ImageList{img},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(ctx, &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 0, res.NumErrors, "retry path should complete without error")
		assert.GreaterOrEqual(t, callCount, 2, "NewRegFN should be called at least twice (initial + retry)")
	})

	// GetTags returns non-auth error (e.g. 500): no retry, one error counted.
	t.Run("GetTags non-auth error no retry", func(t *testing.T) {
		callCount := 0
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			callCount++
			// 500 is not an auth error, so no retry; use a plain error to simulate it
			regMock.On("Tags", mock.Anything).Return([]string(nil), errors.New("internal server error"))
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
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
			},
			Images: ImageList{
				NewImage(image.NewFromIdentifier("jannfis/foobar:1.0.0")),
			},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 1, res.NumErrors)
		assert.Equal(t, 0, res.NumImagesUpdated)
		assert.Equal(t, 1, callCount, "NewRegFN should be called once (no retry for non-auth error)")
	})

	// ErrCredentialsInvalid retry: first GetTags returns 401, retry still fails (e.g. second GetTags returns error).
	t.Run("ErrCredentialsInvalid retry still fails", func(t *testing.T) {
		regConfig := `
registries:
- name: Docker Hub
  prefix: docker.io
  api_url: https://registry-1.docker.io
  defaultns: library
  credsexpire: 1s
  credentials: secret:foo/bar#creds
`
		regList, err := registry.ParseRegistryConfiguration(regConfig)
		require.NoError(t, err)
		require.NotEmpty(t, regList.Items)
		ctx := context.Background()
		err = registry.AddRegistryEndpointFromConfig(ctx, regList.Items[0])
		require.NoError(t, err)
		defer registry.RestoreDefaultRegistryConfiguration(ctx)

		authErr2 := errcode.Errors{errcode.ErrorCodeUnauthorized.WithMessage("unauthorized")}
		callCount := 0
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			callCount++
			// Both first and second Tags call return auth error so retry also fails.
			regMock.On("Tags", mock.Anything).Return([]string(nil), authErr2)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeClientsetWithResources(fixture.NewSecret("foo", "bar", map[string][]byte{"creds": []byte("myuser:mypass")})),
			},
		}

		// Use docker.io prefix so GetRegistryEndpoint uses our config with CredsExpire
		img := NewImage(image.NewFromIdentifier("dummy=docker.io/jannfis/foobar:1.0.0"))

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"docker.io/jannfis/foobar:1.0.0",
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"docker.io/jannfis/foobar:1.0.0",
						},
					},
				},
			},
			Images: ImageList{img},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(ctx, &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 1, res.NumErrors)
		assert.Equal(t, 0, res.NumImagesUpdated)
		assert.GreaterOrEqual(t, callCount, 2, "NewRegFN should be called at least twice (initial + retry)")
	})

	t.Run("Test skip because of image not in list", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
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
			},
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("jannfis/barbar:1.0.1")),
			},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 1, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 0, res.NumImagesConsidered)
		assert.Equal(t, 0, res.NumImagesUpdated)
	})

	t.Run("Test skip because of image up-to-date", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"jannfis/foobar:1.0.1",
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"jannfis/foobar:1.0.1",
						},
					},
				},
			},
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("jannfis/foobar:1.0.1")),
			},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 0, res.NumImagesUpdated)
	})

	t.Run("Test update because of image registry changed", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		containerImg := image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1")
		iuImg := NewImage(containerImg)
		iuImg.KustomizeImageName = "jannfis/foobar"
		iuImg.ContainerImage.KustomizeImage = image.NewFromIdentifier("jannfis/foobar")
		iuImg.ForceUpdate = false
		imageList := ImageList{iuImg}
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"jannfis/foobar:1.0.1",
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"jannfis/foobar:1.0.1",
						},
					},
				},
			},
			Images: imageList,
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 1, res.NumImagesUpdated)
	})

	t.Run("Test not updated because kustomize image is the same", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		containerImg := image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1")
		iuImg := NewImage(containerImg)
		iuImg.KustomizeImageName = "jannfis/foobar"
		iuImg.ForceUpdate = false
		imageList := ImageList{iuImg}
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"jannfis/foobar:1.0.1",
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"gcr.io/jannfis/foobar:1.0.1",
						},
					},
				},
			},
			Images: imageList,
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 0, res.NumImagesUpdated)
	})

	t.Run("Test skip because of match-tag pattern doesn't match", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"one", "two", "three", "four"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"jannfis/foobar:one",
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"jannfis/foobar:one",
						},
					},
				},
			},
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("dummy=jannfis/foobar")),
			},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 0, res.NumErrors)
		// Non-semver tags with default semver strategy yields no valid tags,
		// so the image is skipped rather than treated as up-to-date.
		assert.Equal(t, 1, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 0, res.NumImagesUpdated)
	})

	t.Run("Test skip because of ignored", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"one", "two", "three", "four"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"jannfis/foobar:one",
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"jannfis/foobar:one",
						},
					},
				},
			},
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("dummy=jannfis/foobar")),
			},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 0, res.NumErrors)
		// Non-semver tags with default semver strategy yields no valid tags,
		// so the image is skipped rather than treated as up-to-date.
		assert.Equal(t, 1, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 0, res.NumImagesUpdated)
	})

	t.Run("Update from inferred registry", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1", "1.0.2"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"example.io/jannfis/example:1.0.1",
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"example.io/jannfis/example:1.0.1",
						},
					},
				},
			},
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("example.io/jannfis/example:1.0.x")),
			},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 1, res.NumImagesUpdated)
	})

	t.Run("Test error on generic registry client failure", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			return nil, errors.New("some error")
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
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
			},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("jannfis/foobar:1.0.1")),
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 1, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 0, res.NumImagesUpdated)
	})

	t.Run("Test error on failure to list tags", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return(nil, errors.New("some error"))
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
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
			},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("jannfis/foobar:1.0.1")),
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 1, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 0, res.NumImagesUpdated)
	})

	t.Run("Test skip when registry returns empty tags (issue #1242)", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"jannfis/foobar:1.0.1",
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"jannfis/foobar:1.0.1",
						},
					},
				},
			},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("jannfis/foobar:1.0.1")),
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 1, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 0, res.NumImagesUpdated)
	})

	t.Run("Test skip when force-update image has no live tag and registry returns empty tags (issue #1218)", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// db-migrations is not part of the application's live image summary (e.g. an
		// initContainer image pointed at a different registry than what's currently
		// deployed). force-update is required for it to be considered at all, which
		// makes GetImagesFromApplication add it with a nil live tag.
		dbMigrationsImage := NewImage(image.NewFromIdentifier("jannfis/db-migrations"))
		dbMigrationsImage.ForceUpdate = true

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{},
					},
				},
			},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
			Images: ImageList{dbMigrationsImage},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 1, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 0, res.NumImagesUpdated)
		// No blank-tag image parameter should be written to the application spec.
		assert.Empty(t, appImages.Application.Spec.Source.Kustomize.Images)
	})

	t.Run("Test error on improper semver in tag", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.0", "1.0.1"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"jannfis/foobar:stable",
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"jannfis/foobar:stable",
						},
					},
				},
			},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("jannfis/foobar:stable")),
			},
		}
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Equal(t, 1, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 0, res.NumImagesUpdated)
	})

	t.Run("Test Kubernetes Job with forceUpdate and digest strategy (issue #1344)", func(t *testing.T) {
		// This test reproduces the scenario from issue #1344:
		// - Application uses a Kubernetes Job (not in app.Status.Summary.Images)
		// - forceUpdate: true is set
		// - updateStrategy: "digest" is used
		// - A version constraint (tag) is provided

		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.MatchedBy(func(s string) bool {
				return s == "org/job-image"
			})).Return(nil)
			// Return the tag that matches our version constraint
			regMock.On("Tags", mock.Anything).Return([]string{"latest"}, nil)

			// For digest strategy, we need to mock ManifestForTag and TagMetadata
			meta1 := &schema2.DeserializedManifest{}
			regMock.On("ManifestForTag", mock.Anything, "latest").Return(meta1, nil)
			// Create a digest as [32]byte array
			var digest [32]byte
			copy(digest[:], []byte("abcdef1234567890"))
			regMock.On("TagMetadata", mock.Anything, mock.Anything, mock.Anything).Return(&tag.TagInfo{
				CreatedAt: time.Unix(1234567890, 0),
				Digest:    digest,
			}, nil)

			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// Image configuration with forceUpdate and digest strategy
		// The tag "latest" serves as the version constraint for digest strategy
		containerImg := image.NewFromIdentifier("job-image=gcr.io/org/job-image:latest")
		iuImg := NewImage(containerImg)
		iuImg.KustomizeImageName = "org/job-image"
		iuImg.ForceUpdate = true
		iuImg.UpdateStrategy = image.StrategyDigest

		imageList := ImageList{iuImg}

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "job-app",
					Namespace: "default",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						// Empty images list - simulating a Kubernetes Job that doesn't
						// appear in the application status
						Images: []string{},
					},
				},
			},
			Images: imageList,
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}

		// Before the fix for issue #1344, this would fail with:
		// "cannot use update strategy 'digest' for image... without a version constraint"
		// because the constraint was lost when setting ImageTag to nil
		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())

		// Verify the update succeeded
		assert.Equal(t, 0, res.NumErrors, "Should not have errors with forceUpdate + digest strategy")
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 1, res.NumImagesUpdated, "Image should be updated with digest")

		// Verify the kustomize image was updated with the digest
		require.Len(t, appImages.Application.Spec.Source.Kustomize.Images, 1)
		updatedImage := string(appImages.Application.Spec.Source.Kustomize.Images[0])
		assert.Contains(t, updatedImage, "gcr.io/org/job-image")
		assert.Contains(t, updatedImage, "latest")
		assert.Contains(t, updatedImage, "sha256:", "Image should include digest")

		// The constraint on the original image must still be present.
		require.NotNil(t, iuImg.ContainerImage.ImageTag)
		assert.Equal(t, "latest", iuImg.ContainerImage.ImageTag.TagName)
	})

	// Test for issue #1357: digest update strategy with suffixed tags (e.g., "latest-bookworm")
	// Previously, when an image like "nginx:latest-bookworm@sha256:..." was parsed, the tag name
	// "latest-bookworm" was lost, causing alternating commits between the correct tag and "latest".
	// This test verifies that the tag name is preserved correctly across multiple update cycles.
	t.Run("Test digest update strategy with suffixed tag preserves tag name (issue #1357)", func(t *testing.T) {
		// Use a proper 32-byte hash that when hex-encoded becomes a valid SHA256 digest
		// The bytes 0x12, 0x34, 0x56, 0x78... become "1234567890abcdef..." when hex-encoded
		digestBytes := [32]byte{
			0x12, 0x34, 0x56, 0x78, 0x90, 0xab, 0xcd, 0xef,
			0x12, 0x34, 0x56, 0x78, 0x90, 0xab, 0xcd, 0xef,
			0x12, 0x34, 0x56, 0x78, 0x90, 0xab, 0xcd, 0xef,
			0x12, 0x34, 0x56, 0x78, 0x90, 0xab, 0xcd, 0xef,
		}
		testDigest := "sha256:1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"

		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"latest-bookworm"}, nil)
			// Mock ManifestForTag to return metadata with the digest
			meta1 := &schema2.DeserializedManifest{}
			regMock.On("ManifestForTag", mock.Anything, "latest-bookworm").Return(meta1, nil)
			// Mock TagMetadata to return the tag info with digest
			regMock.On("TagMetadata", mock.Anything, mock.Anything, mock.Anything).Return(&tag.TagInfo{
				CreatedAt: time.Now(),
				Digest:    digestBytes,
			}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// Image configuration with digest update strategy and suffixed tag
		containerImg := image.NewFromIdentifier("nginx=docker.io/library/nginx:latest-bookworm")
		iuImg := NewImage(containerImg)
		iuImg.UpdateStrategy = image.StrategyDigest

		imageList := ImageList{iuImg}

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								// Initial state: just the tag without digest
								"docker.io/library/nginx:latest-bookworm",
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"docker.io/library/nginx:latest-bookworm",
						},
					},
				},
			},
			Images: imageList,
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}

		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())

		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 0, res.NumSkipped)
		assert.Equal(t, 1, res.NumApplicationsProcessed)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 1, res.NumImagesUpdated)

		// Verify the updated image has both the tag name AND the digest
		require.Len(t, appImages.Application.Spec.Source.Kustomize.Images, 1)
		updatedImage := string(appImages.Application.Spec.Source.Kustomize.Images[0])

		// The image should contain the original tag "latest-bookworm"
		assert.Contains(t, updatedImage, "latest-bookworm", "Updated image should preserve the tag name 'latest-bookworm'")

		// The image should also contain a digest
		assert.Contains(t, updatedImage, "@sha256:", "Updated image should contain a digest")

		// Now simulate the second update cycle - this is where the bug manifested
		// The image now has both tag and digest: "nginx:latest-bookworm@sha256:..."
		// Parse this image and verify it correctly extracts both tag name and digest
		parsedImage := image.NewFromIdentifier(updatedImage)

		// This is the critical assertion for issue #1357:
		// The parsed image should have TagName = "latest-bookworm", not empty
		require.NotNil(t, parsedImage.ImageTag)
		assert.Equal(t, "latest-bookworm", parsedImage.ImageTag.TagName,
			"Parsed image should preserve tag name 'latest-bookworm', not lose it to 'latest'")

		// Simulate a second update with the same digest - should NOT trigger an update
		// because the digest hasn't changed
		containerImg2 := image.NewFromIdentifier("nginx=docker.io/library/nginx:latest-bookworm")
		iuImg2 := NewImage(containerImg2)
		iuImg2.UpdateStrategy = image.StrategyDigest

		imageList2 := ImageList{iuImg2}

		// Create a new app state with the previously updated image (tag + digest)
		appImages2 := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								// State after first update: tag + digest
								v1alpha1.KustomizeImage("docker.io/library/nginx:latest-bookworm@" + testDigest),
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"docker.io/library/nginx:latest-bookworm@" + testDigest,
						},
					},
				},
			},
			Images: imageList2,
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}

		res2 := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages2,
			DryRun:     false,
		}, NewSyncIterationState())

		// No update should occur because the digest is the same
		assert.Equal(t, 0, res2.NumErrors)
		assert.Equal(t, 0, res2.NumImagesUpdated, "No update should occur when digest hasn't changed")

		// Verify the image still has the correct tag name after being parsed
		updatedImage2 := string(appImages2.Application.Spec.Source.Kustomize.Images[0])
		assert.Contains(t, updatedImage2, "latest-bookworm",
			"Image should still contain 'latest-bookworm' after second update cycle")
	})

	// Test for issue #1357: Two tags pointing to the same digest should be considered equal
	// In the reported issue, the user has tags like "latest" and "latest-bookworm" both pointing
	// to the same digest. When using digest update strategy, switching between these tags
	// should NOT trigger an update since they resolve to the same content.
	t.Run("Test two tags with same digest are considered equal (issue #1357)", func(t *testing.T) {
		// Both tags will return the same digest
		sharedDigestBytes := [32]byte{
			0x12, 0x34, 0x56, 0x78, 0x90, 0xab, 0xcd, 0xef,
			0x12, 0x34, 0x56, 0x78, 0x90, 0xab, 0xcd, 0xef,
			0x12, 0x34, 0x56, 0x78, 0x90, 0xab, 0xcd, 0xef,
			0x12, 0x34, 0x56, 0x78, 0x90, 0xab, 0xcd, 0xef,
		}
		sharedDigest := "sha256:1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"

		// Mock registry that returns BOTH tags, and both resolve to the same digest
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			// Return both tags - "latest" and "latest-bookworm" both exist
			regMock.On("Tags", mock.Anything).Return([]string{"latest", "latest-bookworm"}, nil)

			// Both tags return manifests
			metaLatest := &schema2.DeserializedManifest{}
			regMock.On("ManifestForTag", mock.Anything, "latest").Return(metaLatest, nil)

			metaBookworm := &schema2.DeserializedManifest{}
			regMock.On("ManifestForTag", mock.Anything, "latest-bookworm").Return(metaBookworm, nil)

			// CRITICAL: Both tags return the SAME digest
			regMock.On("TagMetadata", mock.Anything, mock.Anything, mock.Anything).Return(&tag.TagInfo{
				CreatedAt: time.Now(),
				Digest:    sharedDigestBytes,
			}, nil)

			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// User wants to track "latest-bookworm" tag with digest strategy
		containerImg := image.NewFromIdentifier("nginx=docker.io/library/nginx:latest-bookworm")
		iuImg := NewImage(containerImg)
		iuImg.UpdateStrategy = image.StrategyDigest

		imageList := ImageList{iuImg}

		// Application currently has "latest" tag with the SAME digest
		// This simulates the scenario where both tags point to the same image content
		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								// Current state: "latest" tag with the shared digest
								v1alpha1.KustomizeImage("docker.io/library/nginx:latest@" + sharedDigest),
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{
							"docker.io/library/nginx:latest@" + sharedDigest,
						},
					},
				},
			},
			Images: imageList,
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}

		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())

		// Since both "latest" and "latest-bookworm" resolve to the same digest,
		// NO update should occur - the content is identical
		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 0, res.NumImagesUpdated,
			"No update should occur when two different tags point to the same digest")

		// Verify the image was NOT changed (still has "latest" tag, not "latest-bookworm")
		updatedImage := string(appImages.Application.Spec.Source.Kustomize.Images[0])
		assert.Contains(t, updatedImage, "latest@"+sharedDigest,
			"Image should remain unchanged since digest is the same")
	})

	// ---------------------------------------------------------------------------
	// Image-signature verification branches (update.go lines 201-223)
	// ---------------------------------------------------------------------------

	// verifyAppImages is a minimal helper that wires up a single-image kustomize
	// Application for the verification tests.  The returned ApplicationImages uses
	// the image "gcr.io/jannfis/foobar" with a semver >=1.0.1 constraint so that
	// the mock registry (returning "1.0.1" and "1.0.2") always picks "1.0.2" as
	// the new tag — and the early-return path in GetTags never calls ManifestForTag.
	verifyAppImages := func(iuImg *Image) *ApplicationImages {
		return &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{Name: "guestbook", Namespace: "guestbook"},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{"jannfis/foobar:1.0.1"},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{"gcr.io/jannfis/foobar:1.0.1"},
					},
				},
			},
			WriteBackConfig: &WriteBackConfig{Method: WriteBackApplication},
			Images:          ImageList{iuImg},
		}
	}

	verifyKubeClient := kube.ImageUpdaterKubernetesClient{
		KubeClient: &registryKube.KubernetesClient{
			Clientset: fake.NewFakeKubeClient(),
		},
	}

	t.Run("image verification disabled per-image proceeds to update", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1", "1.0.2"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		iuImg := NewImage(image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1"))
		// EnableVerification is false by default

		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &verifyKubeClient,
			UpdateApp:  verifyAppImages(iuImg),
		}, NewSyncIterationState())

		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 1, res.NumImagesUpdated)
	})

	t.Run("verification enabled but no method configured counts as error", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1", "1.0.2"}, nil)
			return &regMock, nil
		}

		iuImg := NewImage(image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1"))
		iuImg.EnableVerification = true
		// Verify intentionally left nil — simulates a bug where EnableVerification=true
		// but no verification method was configured; should count as an error.

		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argomock.ArgoCD{},
			KubeClient: &verifyKubeClient,
			UpdateApp:  verifyAppImages(iuImg),
		}, NewSyncIterationState())

		assert.Equal(t, 1, res.NumErrors)
		assert.Equal(t, 0, res.NumImagesUpdated)
	})

	t.Run("cosign-key verification fetch failure counts as error", func(t *testing.T) {
		// ManifestForTag is called by fetchTagSignatures (slow path — ManifestDigest
		// is not cached for SemVer tags).  Returning an error forces VerifyWithPublicKey
		// to fail, which increments NumErrors and skips the update.
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1", "1.0.2"}, nil)
			regMock.On("ManifestForTag", mock.Anything, mock.Anything).Return(nil, fmt.Errorf("registry unavailable"))
			return &regMock, nil
		}

		iuImg := NewImage(image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1"))
		iuImg.EnableVerification = true

		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argomock.ArgoCD{},
			KubeClient: &verifyKubeClient,
			UpdateApp:  verifyAppImages(iuImg),
		}, NewSyncIterationState())

		assert.Equal(t, 1, res.NumErrors)
		assert.Equal(t, 0, res.NumImagesUpdated)
	})

	t.Run("cosign-key verification succeeds proceeds to update", func(t *testing.T) {
		// Generate a real ECDSA key pair for this test.
		priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
		require.NoError(t, err)
		pemPub := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))

		// Build a DSSE bundle JSON signed with priv, matching what cosign 2.x produces.
		// The mock ManifestForTag returns a zero-value schema2.DeserializedManifest
		// whose Payload() is nil, so godigest.FromBytes(nil) is the image manifest digest.
		payloadType := "application/vnd.dev.cosign.simplesigning.v1+json"
		imgManifestDigest := godigest.FromBytes(nil).String()
		payload := fmt.Appendf(nil,
			`{"critical":{"image":{"docker-manifest-digest":"%s"}}}`,
			imgManifestDigest,
		)
		pae := append(
			fmt.Appendf(nil, "DSSEv1 %d %s %d ", len(payloadType), payloadType, len(payload)),
			payload...,
		)
		paeHash := sha256.Sum256(pae)
		rawSig, err := ecdsa.SignASN1(rand.Reader, priv, paeHash[:])
		require.NoError(t, err)

		blobJSON := fmt.Sprintf(
			`{"dsseEnvelope":{"payload":"%s","payloadType":"%s","signatures":[{"sig":"%s"}]}}`,
			base64.StdEncoding.EncodeToString(payload),
			payloadType,
			base64.StdEncoding.EncodeToString(rawSig),
		)
		blobBytes := []byte(blobJSON)
		blobDgst := godigest.FromBytes(blobBytes)

		// OCI manifest for the sigstore bundle — one layer whose Digest is blobDgst.
		sigManifest := &ocischema.DeserializedManifest{
			Manifest: ocischema.Manifest{
				Layers: []distribution.Descriptor{
					{
						MediaType: "application/vnd.dev.sigstore.bundle.v0.3+json",
						Digest:    blobDgst,
						Size:      int64(len(blobBytes)),
					},
				},
			},
		}
		// Arbitrary but valid digest used as the sig-artifact referrer digest.
		sigArtifactDgst := godigest.FromBytes([]byte("sig-manifest"))

		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1", "1.0.2"}, nil)
			// Called by fetchTagSignatures slow-path (ManifestDigest not cached for SemVer tags).
			regMock.On("ManifestForTag", mock.Anything, mock.Anything).Return(&schema2.DeserializedManifest{}, nil)
			// Referrers returns a single sigstore-bundle referrer.
			regMock.On("Referrers", mock.Anything, mock.Anything).Return([]distribution.Descriptor{
				{
					MediaType:    "application/vnd.oci.image.manifest.v1+json",
					ArtifactType: "application/vnd.dev.sigstore.bundle.v0.3+json",
					Digest:       sigArtifactDgst,
				},
			}, nil)
			regMock.On("ManifestForDigest", mock.Anything, mock.Anything).Return(sigManifest, nil)
			regMock.On("BlobContent", mock.Anything, mock.Anything).Return(blobBytes, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		iuImg := NewImage(image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1"))
		iuImg.EnableVerification = true
		iuImg.Verify = &image.Verify{CosignKey: pemPub}

		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &verifyKubeClient,
			UpdateApp:  verifyAppImages(iuImg),
		}, NewSyncIterationState())

		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 1, res.NumImagesUpdated)
	})

	// Regression test for #1547: when two containers share the same image name
	// and tag but their digests have diverged, the live image list
	// (Status.Summary.Images) is alias-less and de-duplicated by full reference.
	// A plain ContainsImage lookup returns the first name match — a sibling
	// container that was already updated — hiding the tracked container's pending
	// update. Without the fix this reports images_updated=0; with it, the tracked
	// container is updated to the new digest.
	t.Run("Test digest update when a sibling container shares the image name and tag (#1547)", func(t *testing.T) {
		newDigest := "sha256:1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
		newDigestBytes := [32]byte{
			0x12, 0x34, 0x56, 0x78, 0x90, 0xab, 0xcd, 0xef,
			0x12, 0x34, 0x56, 0x78, 0x90, 0xab, 0xcd, 0xef,
			0x12, 0x34, 0x56, 0x78, 0x90, 0xab, 0xcd, 0xef,
			0x12, 0x34, 0x56, 0x78, 0x90, 0xab, 0xcd, 0xef,
		}
		// A different, older digest that our tracked container is still pinned to.
		oldDigest := "sha256:0000000000000000000000000000000000000000000000000000000000000000"

		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"latest"}, nil)
			meta := &schema2.DeserializedManifest{}
			regMock.On("ManifestForTag", mock.Anything, "latest").Return(meta, nil)
			// The mutable "latest" tag now resolves to the NEW digest.
			regMock.On("TagMetadata", mock.Anything, mock.Anything, mock.Anything).Return(&tag.TagInfo{
				CreatedAt: time.Now(),
				Digest:    newDigestBytes,
			}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// We track one alias ("web"), still pinned to the old digest.
		containerImg := image.NewFromIdentifier("web=docker.io/library/nginx:latest")
		iuImg := NewImage(containerImg)
		iuImg.UpdateStrategy = image.StrategyDigest

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								// Our tracked container ("web") is still on the old digest.
								v1alpha1.KustomizeImage("docker.io/library/nginx:latest@" + oldDigest),
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						// A sibling container ("worker") sharing the same image name and
						// tag was already bumped to the new digest and is listed first;
						// our tracked container is still on the old digest.
						Images: []string{
							"docker.io/library/nginx:latest@" + newDigest,
							"docker.io/library/nginx:latest@" + oldDigest,
						},
					},
				},
			},
			Images: ImageList{iuImg},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}

		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())

		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 1, res.NumImagesConsidered)
		// The tracked container must be updated to the new digest, even though a
		// sibling container already carries it in the (alias-less) live image list.
		assert.Equal(t, 1, res.NumImagesUpdated,
			"tracked container must be updated even when a sibling shares the image name and tag")
		updatedImage := string(appImages.Application.Spec.Source.Kustomize.Images[0])
		assert.Contains(t, updatedImage, "@"+newDigest,
			"tracked container should be updated to the new digest")
	})

	// Regression test for #1547 Phase 3: after an Argo CD sync, the running image
	// is recorded in Status.Summary.Images as a BARE digest (no tag name). For an
	// up-to-date digest-strategy image, the "already up to date" branch re-writes
	// the Helm tag parameter from the tag-less running image, so the tracked tag
	// name (e.g. "develop") is lost and rewritten as "latest@<digest>" — data
	// corruption that also produces a commit every reconcile cycle. The written
	// tag must preserve the tracked tag name instead.
	t.Run("Test digest up-to-date image keeps its tag when the running image is a bare digest (#1547 phase 3)", func(t *testing.T) {
		digest := "sha256:1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
		digestBytes := [32]byte{
			0x12, 0x34, 0x56, 0x78, 0x90, 0xab, 0xcd, 0xef,
			0x12, 0x34, 0x56, 0x78, 0x90, 0xab, 0xcd, 0xef,
			0x12, 0x34, 0x56, 0x78, 0x90, 0xab, 0xcd, 0xef,
			0x12, 0x34, 0x56, 0x78, 0x90, 0xab, 0xcd, 0xef,
		}

		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"develop"}, nil)
			meta := &schema2.DeserializedManifest{}
			regMock.On("ManifestForTag", mock.Anything, "develop").Return(meta, nil)
			regMock.On("TagMetadata", mock.Anything, mock.Anything, mock.Anything).Return(&tag.TagInfo{
				CreatedAt: time.Now(),
				Digest:    digestBytes,
			}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		containerImg := image.NewFromIdentifier("web=docker.io/library/nginx:develop")
		iuImg := NewImage(containerImg)
		iuImg.UpdateStrategy = image.StrategyDigest
		iuImg.HelmImageName = "image.name"
		iuImg.HelmImageTag = "image.tag"

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Helm: &v1alpha1.ApplicationSourceHelm{
							Parameters: []v1alpha1.HelmParameter{
								// Current, correct state: tag name preserved with the digest.
								{Name: "image.name", Value: "docker.io/library/nginx", ForceString: true},
								{Name: "image.tag", Value: "develop@" + digest, ForceString: true},
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeHelm,
					Summary: v1alpha1.ApplicationSummary{
						// Phase 3: Argo CD records the running image as a BARE digest,
						// with no tag name.
						Images: []string{"docker.io/library/nginx@" + digest},
					},
				},
			},
			Images: ImageList{iuImg},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
		}

		res := UpdateApplication(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())

		require.Equal(t, 0, res.NumErrors)

		var tagValue string
		for _, p := range appImages.Application.Spec.Source.Helm.Parameters {
			if p.Name == "image.tag" {
				tagValue = p.Value
			}
		}
		// The tracked tag name must survive; it must NOT be rewritten to "latest".
		assert.Equal(t, "develop@"+digest, tagValue,
			"up-to-date image must keep its tracked tag name, not degrade to latest@<digest>")
	})
}

func Test_MarshalParamsOverride(t *testing.T) {
	t.Run("Valid Kustomize source", func(t *testing.T) {
		expected := `
kustomize:
  images:
  - baz
  - foo
  - bar
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Kustomize: &v1alpha1.ApplicationSourceKustomize{
						Images: v1alpha1.KustomizeImages{
							"foo",
							"bar",
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}
		originalData := []byte(`
kustomize:
  images:
  - baz
`)
		// This test doesn't use helmvalues, but we populate Images for consistency.
		applicationImages := &ApplicationImages{
			Application: app,
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("nginx")),
			},
		}

		yaml, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yaml)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(yaml)))
	})

	t.Run("Merge images param", func(t *testing.T) {
		expected := `
kustomize:
  images:
  - existing:latest
  - updated:latest
  - new
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Kustomize: &v1alpha1.ApplicationSourceKustomize{
						Images: v1alpha1.KustomizeImages{
							"new",
							"updated:latest",
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}
		originalData := []byte(`
kustomize:
  images:
  - existing:latest
  - updated:old
`)
		applicationImages := &ApplicationImages{
			Application: app,
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("nginx")),
			},
		}

		yaml, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yaml)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(yaml)))
	})

	t.Run("GitHub issue #1411 - should not create duplicates with docker.io explicit vs implicit", func(t *testing.T) {
		// This test reproduces GitHub issue #1411
		// When original data has explicit docker.io registry and new image doesn't,
		// mergeKustomizeOverride incorrectly treats them as different images and creates duplicates
		//
		// The bug is in mergeKustomizeOverride which compares both ImageName AND RegistryURL,
		// but NewFromIdentifier normalizes docker.io to empty string for implicit Docker Hub images
		expected := `
kustomize:
  images:
  - jannfis/foobar:1.0.1
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
				Annotations: map[string]string{
					"argocd-image-updater.argoproj.io/image-list": "jannfis/foobar",
				},
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Kustomize: &v1alpha1.ApplicationSourceKustomize{
						Images: v1alpha1.KustomizeImages{
							// New image without explicit docker.io
							"jannfis/foobar:1.0.1",
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}
		// Original data has explicit docker.io registry
		originalData := []byte(`
kustomize:
  images:
  - docker.io/jannfis/foobar:1.0.0
`)
		applicationImages := &ApplicationImages{
			Application: app,
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("jannfis/foobar")),
			},
		}
		yamlResult, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yamlResult)
		// Should have 1 image, not 2 (no duplicate)
		// If this fails with 2 images, it means the bug is present
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(yamlResult)),
			"Should not create duplicate when docker.io is explicit in original but implicit in new image")
	})

	t.Run("GitHub issue #1411 - multiple update cycles should not accumulate duplicates", func(t *testing.T) {
		// Simulates what happens when the image updater runs multiple times
		// Each cycle reads the previous output and merges new images
		// Without the fix, duplicates accumulate with each cycle

		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
				Annotations: map[string]string{
					"argocd-image-updater.argoproj.io/image-list": "jannfis/foobar",
				},
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Kustomize: &v1alpha1.ApplicationSourceKustomize{
						Images: v1alpha1.KustomizeImages{
							"jannfis/foobar:1.0.1",
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}
		applicationImages := &ApplicationImages{
			Application: app,
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("jannfis/foobar")),
			},
		}

		// Cycle 1: Start with explicit docker.io registry
		originalData := []byte(`
kustomize:
  images:
  - docker.io/jannfis/foobar:1.0.0
`)
		result1, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)

		// Cycle 2: Use output from cycle 1 as input
		result2, err := marshalParamsOverride(context.Background(), applicationImages, result1)
		require.NoError(t, err)

		// Cycle 3: Use output from cycle 2 as input
		result3, err := marshalParamsOverride(context.Background(), applicationImages, result2)
		require.NoError(t, err)

		// After 3 cycles, should still have only 1 image
		expected := `
kustomize:
  images:
  - jannfis/foobar:1.0.1
`
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(result3)),
			"Multiple update cycles should not accumulate duplicate images")
	})

	t.Run("Empty Kustomize source", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}
		applicationImages := &ApplicationImages{
			Application: app,
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("nginx")),
			},
		}

		yaml, err := marshalParamsOverride(context.Background(), applicationImages, nil)
		require.NoError(t, err)
		assert.Empty(t, yaml)
		assert.Equal(t, "", strings.TrimSpace(string(yaml)))
	})

	t.Run("Valid Helm source", func(t *testing.T) {
		// foo and bar are live overrides on the Application that are not
		// managed by any tracked image (the image below uses no alias, so
		// it only manages the default image.name/image.tag parameters).
		// They must not be written to the override file - see GitHub issue
		// #1174.
		expected := `
helm:
  parameters:
  - name: baz
    value: baz
    forcestring: false
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "foo",
								Value:       "bar",
								ForceString: true,
							},
							{
								Name:        "bar",
								Value:       "foo",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
			},
		}

		originalData := []byte(`
helm:
  parameters:
  - name: baz
    value: baz
    forcestring: false
`)
		applicationImages := &ApplicationImages{
			Application: app,
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("nginx")),
			},
		}
		yaml, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yaml)
		assert.Equal(t, strings.TrimSpace(strings.ReplaceAll(expected, "\t", "  ")), strings.TrimSpace(string(yaml)))
	})

	t.Run("Empty originalData error with valid Helm source", func(t *testing.T) {
		// foo and bar are unrelated to the tracked image (see above), so a
		// fresh override file must come out with no parameters at all.
		expected := `
helm:
  parameters: []
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "foo",
								Value:       "bar",
								ForceString: true,
							},
							{
								Name:        "bar",
								Value:       "foo",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
			},
		}

		originalData := []byte(``)
		applicationImages := &ApplicationImages{
			Application: app,
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("nginx")),
			},
		}
		yaml, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yaml)
		assert.Equal(t, strings.TrimSpace(strings.ReplaceAll(expected, "\t", "  ")), strings.TrimSpace(string(yaml)))
	})

	t.Run("Invalid unmarshal originalData error with valid Helm source", func(t *testing.T) {
		// Same as above: foo and bar are unrelated to the tracked image, so
		// the regenerated override file must come out with no parameters.
		expected := `
helm:
  parameters: []
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "foo",
								Value:       "bar",
								ForceString: true,
							},
							{
								Name:        "bar",
								Value:       "foo",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
			},
		}

		originalData := []byte(`random content`)
		applicationImages := &ApplicationImages{
			Application: app,
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("nginx")),
			},
		}
		yaml, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yaml)
		assert.Equal(t, strings.TrimSpace(strings.ReplaceAll(expected, "\t", "  ")), strings.TrimSpace(string(yaml)))
	})

	t.Run("GitHub issue #1174 - only image-managed Helm parameters are committed", func(t *testing.T) {
		expected := `
helm:
  parameters:
  - name: image.name
    value: nginx
    forcestring: true
  - name: image.tag
    value: 1.2.3
    forcestring: true
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "image.name",
								Value:       "nginx",
								ForceString: true,
							},
							{
								Name:        "image.tag",
								Value:       "1.2.3",
								ForceString: true,
							},
							{
								// Set through the Argo CD UI/API, unrelated
								// to any tracked image - must not leak into
								// the git-managed override file.
								Name:        "replicas",
								Value:       "0",
								ForceString: false,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
			},
		}

		applicationImages := &ApplicationImages{
			Application: app,
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("nginx")),
			},
		}
		yaml, err := marshalParamsOverride(context.Background(), applicationImages, nil)
		require.NoError(t, err)
		assert.NotEmpty(t, yaml)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(yaml)))
	})

	t.Run("Empty Helm source", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
			},
		}

		applicationImages := &ApplicationImages{
			Application: app,
			Images: ImageList{
				NewImage(
					image.NewFromIdentifier("nginx")),
			},
		}

		yaml, err := marshalParamsOverride(context.Background(), applicationImages, nil)
		require.NoError(t, err)
		assert.Empty(t, yaml)
	})

	t.Run("Valid Helm source with Helm values file", func(t *testing.T) {
		expected := `
image.name: nginx
image.tag: v1.0.0
replicas: 1
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "image.name",
								Value:       "nginx",
								ForceString: true,
							},
							{
								Name:        "image.tag",
								Value:       "v1.0.0",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:v0.0.0",
					},
				},
			},
		}

		originalData := []byte(`
image.name: nginx
image.tag: v0.0.0
replicas: 1
`)
		im := NewImage(
			image.NewFromIdentifier("nginx"))
		im.HelmImageName = "image.name"
		im.HelmImageTag = "image.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Target: "./test-values.yaml",
			},
		}

		yaml, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yaml)
		assert.Equal(t, strings.TrimSpace(strings.ReplaceAll(expected, "\t", "  ")), strings.TrimSpace(string(yaml)))
	})

	t.Run("Valid Helm source with Helm values file and image-spec", func(t *testing.T) {
		expected := `
image.spec.foo: nginx:v1.0.0
replicas: 1
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "image.spec.foo",
								Value:       "nginx:v1.0.0",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:v0.0.0",
					},
				},
			},
		}

		originalData := []byte(`
image.spec.foo: nginx:v0.0.0
replicas: 1
`)
		im := NewImage(
			image.NewFromIdentifier("nginx"))
		im.HelmImageSpec = "image.spec.foo"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Target: "./test-values.yaml",
			},
		}

		yaml, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yaml)
		assert.Equal(t, strings.TrimSpace(strings.ReplaceAll(expected, "\t", "  ")), strings.TrimSpace(string(yaml)))

		// when image.spec.foo fields are missing in the target helm value file,
		// they should be auto created without corrupting any other pre-existing elements.
		originalData = []byte("test-value1: one")
		expected = `
test-value1: one
image:
  spec:
    foo: nginx:v1.0.0
`

		yaml, err = marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yaml)
		assert.Equal(t, strings.TrimSpace(strings.ReplaceAll(expected, "\t", "  ")), strings.TrimSpace(string(yaml)))
	})

	t.Run("Valid Helm source with Helm values file with multiple images", func(t *testing.T) {
		expected := `
nginx.image.name: nginx
nginx.image.tag: v1.0.0
redis.image.name: redis
redis.image.tag: v1.0.0
replicas: 1
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: []v1alpha1.ApplicationSource{
					{
						Chart: "my-app",
						Helm: &v1alpha1.ApplicationSourceHelm{
							ReleaseName: "my-app",
							ValueFiles:  []string{"$values/some/dir/values.yaml"},
							Parameters: []v1alpha1.HelmParameter{
								{
									Name:        "nginx.image.name",
									Value:       "nginx",
									ForceString: true,
								},
								{
									Name:        "nginx.image.tag",
									Value:       "v1.0.0",
									ForceString: true,
								},
								{
									Name:        "redis.image.name",
									Value:       "redis",
									ForceString: true,
								},
								{
									Name:        "redis.image.tag",
									Value:       "v1.0.0",
									ForceString: true,
								},
							},
						},
						RepoURL:        "https://example.com/example",
						TargetRevision: "main",
					},
					{
						Ref:            "values",
						RepoURL:        "https://example.com/example2",
						TargetRevision: "main",
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeHelm,
					"",
				},
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:v0.0.0",
						"redis:v0.0.0",
					},
				},
			},
		}

		originalData := []byte(`
nginx.image.name: nginx
nginx.image.tag: v0.0.0
redis.image.name: redis
redis.image.tag: v0.0.0
replicas: 1
`)
		imNginx := NewImage(
			image.NewFromIdentifier("nginx=nginx"))
		imNginx.HelmImageName = "nginx.image.name"
		imNginx.HelmImageTag = "nginx.image.tag"
		imRedis := NewImage(
			image.NewFromIdentifier("redis=redis"))
		imRedis.HelmImageName = "redis.image.name"
		imRedis.HelmImageTag = "redis.image.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{imNginx, imRedis},
			WriteBackConfig: &WriteBackConfig{
				Target: "./test-values.yaml",
			},
		}

		yaml, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yaml)
		assert.Equal(t, strings.TrimSpace(strings.ReplaceAll(expected, "\t", "  ")), strings.TrimSpace(string(yaml)))

		// when nginx.* and redis.* fields are missing in the target helm value file,
		// they should be auto created without corrupting any other pre-existing elements.
		originalData = []byte("test-value1: one")
		expected = `
test-value1: one
nginx:
  image:
    tag: v1.0.0
    name: nginx
redis:
  image:
    tag: v1.0.0
    name: redis
`
		yaml, err = marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yaml)
		assert.Equal(t, strings.TrimSpace(strings.ReplaceAll(expected, "\t", "  ")), strings.TrimSpace(string(yaml)))
	})

	t.Run("Helmvalues write-back must not blank tags of non-live images (issue #1584)", func(t *testing.T) {
		// Reproduce the regression from issue #1584:
		// CRD mode with useAnnotations:true + multiple image aliases in a shared helmvalues file.
		// When one alias is updated, non-live aliases must NOT have their tags blanked in the file.
		originalData := []byte(`
image:
  tag: "main-0000000"
  repository: registry.local/aiu/manager
session:
  image:
    tag: "main-0000000"
    repository: registry.local/aiu/session
reaper:
  image:
    tag: "main-0000000"
    repository: registry.local/aiu/reaper
tokenRotator:
  image:
    tag: "main-0000000"
    repository: registry.local/aiu/token_rotator
`)
		// Only manager is live in the cluster
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "aiu-repro",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/repo",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						// Simulates state after SetHelmImage(manager, "main-1111111"):
						// only manager params are set, because session/reaper/tokenRotator are not live.
						Parameters: []v1alpha1.HelmParameter{
							{Name: "image.repository", Value: "registry.local/aiu/manager", ForceString: true},
							{Name: "image.tag", Value: "main-1111111", ForceString: true},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					// Only manager is live; session, reaper, tokenRotator are not
					Images: []string{"registry.local/aiu/manager:main-0000000"},
				},
			},
		}

		// All four images are configured (as they would be from annotations or CRD)
		imManager := NewImage(image.NewFromIdentifier("manager=registry.local/aiu/manager"))
		imManager.HelmImageName = "image.repository"
		imManager.HelmImageTag = "image.tag"

		imSession := NewImage(image.NewFromIdentifier("session=registry.local/aiu/session"))
		imSession.HelmImageName = "session.image.repository"
		imSession.HelmImageTag = "session.image.tag"

		imReaper := NewImage(image.NewFromIdentifier("reaper=registry.local/aiu/reaper"))
		imReaper.HelmImageName = "reaper.image.repository"
		imReaper.HelmImageTag = "reaper.image.tag"

		imTokenRotator := NewImage(image.NewFromIdentifier("tokenrotator=registry.local/aiu/token_rotator"))
		imTokenRotator.HelmImageName = "tokenRotator.image.repository"
		imTokenRotator.HelmImageTag = "tokenRotator.image.tag"

		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{imManager, imSession, imReaper, imTokenRotator},
			WriteBackConfig: &WriteBackConfig{
				Target: "./env/values.yaml",
			},
		}

		result, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		require.NotEmpty(t, result)

		// Manager tag must be updated to the new value
		assert.Contains(t, string(result), "main-1111111")

		// Non-live images' tags must NOT be blanked - they must keep their original values
		assert.NotContains(t, string(result), `tag: ""`)
		assert.Contains(t, string(result), "main-0000000", "non-live image tags must be preserved")
	})

	t.Run("Valid Helm source with Helm values file with multiple aliases", func(t *testing.T) {
		expected := `
foo.image.name: nginx
foo.image.tag: v1.0.0
bar.image.name: nginx
bar.image.tag: v1.0.0
bbb.image.name: nginx
bbb.image.tag: v1.0.0
replicas: 1
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: []v1alpha1.ApplicationSource{
					{
						Chart: "my-app",
						Helm: &v1alpha1.ApplicationSourceHelm{
							ReleaseName: "my-app",
							ValueFiles:  []string{"$values/some/dir/values.yaml"},
							Parameters: []v1alpha1.HelmParameter{
								{
									Name:        "foo.image.name",
									Value:       "nginx",
									ForceString: true,
								},
								{
									Name:        "foo.image.tag",
									Value:       "v1.0.0",
									ForceString: true,
								},
								{
									Name:        "bar.image.name",
									Value:       "nginx",
									ForceString: true,
								},
								{
									Name:        "bar.image.tag",
									Value:       "v1.0.0",
									ForceString: true,
								},
								{
									Name:        "bbb.image.name",
									Value:       "nginx",
									ForceString: true,
								},
								{
									Name:        "bbb.image.tag",
									Value:       "v1.0.0",
									ForceString: true,
								},
							},
						},
						RepoURL:        "https://example.com/example",
						TargetRevision: "main",
					},
					{
						Ref:            "values",
						RepoURL:        "https://example.com/example2",
						TargetRevision: "main",
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeHelm,
					"",
				},
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:v0.0.0",
					},
				},
			},
		}

		originalData := []byte(`
foo.image.name: nginx
foo.image.tag: v0.0.0
bar.image.name: nginx
bar.image.tag: v0.0.0
bbb.image.name: nginx
bbb.image.tag: v0.0.0
replicas: 1
`)
		imFoo := NewImage(
			image.NewFromIdentifier("foo=nginx"))
		imFoo.HelmImageName = "foo.image.name"
		imFoo.HelmImageTag = "foo.image.tag"
		imBar := NewImage(
			image.NewFromIdentifier("bar=nginx"))
		imBar.HelmImageName = "bar.image.name"
		imBar.HelmImageTag = "bar.image.tag"
		imBbb := NewImage(
			image.NewFromIdentifier("bbb=nginx"))
		imBbb.HelmImageName = "bbb.image.name"
		imBbb.HelmImageTag = "bbb.image.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{imFoo, imBar, imBbb},
			WriteBackConfig: &WriteBackConfig{
				Target: "./test-values.yaml",
			},
		}

		yaml, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yaml)
		assert.Equal(t, strings.TrimSpace(strings.ReplaceAll(expected, "\t", "  ")), strings.TrimSpace(string(yaml)))
	})

	t.Run("Failed to setValue image parameter name", func(t *testing.T) {
		expected := `
test-value1: one
image:
  name: nginx
  tag: v1.0.0
replicas: 1
`

		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "image.name",
								Value:       "nginx",
								ForceString: true,
							},
							{
								Name:        "image.tag",
								Value:       "v1.0.0",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:v0.0.0",
					},
				},
			},
		}

		originalData := []byte(`
test-value1: one
image:
  name: nginx
replicas: 1
`)

		im := NewImage(
			image.NewFromIdentifier("nginx"))
		im.HelmImageName = "image.name"
		im.HelmImageTag = "image.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Target: "./test-values.yaml",
			},
		}

		yaml, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yaml)
		assert.Equal(t, strings.TrimSpace(strings.ReplaceAll(expected, "\t", "  ")), strings.TrimSpace(string(yaml)))
	})

	t.Run("Failed to setValue image parameter version", func(t *testing.T) {
		expected := `
image:
  tag: v1.0.0
  name: nginx
replicas: 1
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "image.name",
								Value:       "nginx",
								ForceString: true,
							},
							{
								Name:        "image.tag",
								Value:       "v1.0.0",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:v0.0.0",
					},
				},
			},
		}

		originalData := []byte(`
image:
  tag: v0.0.0
replicas: 1
`)

		im := NewImage(
			image.NewFromIdentifier("nginx"))
		im.HelmImageName = "image.name"
		im.HelmImageTag = "image.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Target: "./test-values.yaml",
			},
		}

		yaml, err := marshalParamsOverride(context.Background(), applicationImages, originalData)

		require.NoError(t, err)
		assert.NotEmpty(t, yaml)
		assert.Equal(t, strings.TrimSpace(strings.ReplaceAll(expected, "\t", "  ")), strings.TrimSpace(string(yaml)))
	})

	t.Run("No image-tag written for helmvalues write-back-target when only image-name is set", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "image.name",
								Value:       "nginx",
								ForceString: true,
							},
							{
								Name:        "image.tag",
								Value:       "v1.0.0",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:v0.0.0",
					},
				},
			},
		}

		originalData := []byte(`random: yaml`)
		im := NewImage(
			image.NewFromIdentifier("nginx"))
		im.HelmImageName = "image.name"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Target: "./test-values.yaml",
			},
		}

		yaml, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.Contains(t, string(yaml), "name: nginx")
		assert.NotContains(t, string(yaml), "tag:")
	})

	t.Run("SourceHydrator app with helmvalues write-back-target renders the new tag", func(t *testing.T) {
		// End-to-end form of https://github.com/argoproj-labs/argocd-image-updater/issues/1809.
		// setAppImage stages the new tag and marshalParamsOverride reads the source back a
		// second time to build the diff; before the fix that second read saw an unmodified
		// DrySource, fell back to the live (old) tag, and produced a file identical to the
		// one already committed - so the updater logged success but never pushed anything.
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "myapp", Namespace: "argocd"},
			Spec: v1alpha1.ApplicationSpec{
				SourceHydrator: &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						RepoURL:        "https://example.com/repo.git",
						Path:           "chart",
						TargetRevision: "main",
					},
					SyncSource: v1alpha1.SyncSource{TargetBranch: "env/dev", Path: "chart"},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				// Argo CD reports the sync source (rendered manifests) here, not the dry source.
				SourceType: v1alpha1.ApplicationSourceTypeDirectory,
				Summary:    v1alpha1.ApplicationSummary{Images: []string{"nginx:1.0.0"}},
			},
		}

		im := NewImage(image.NewFromIdentifier("nginx=nginx:1.0.0"))
		im.HelmImageName = "image.name"
		im.HelmImageTag = "image.tag"
		wbc := &WriteBackConfig{Method: WriteBackGit, Target: "./values.yaml"}

		require.Equal(t, ApplicationTypeHelm, GetApplicationType(&app, wbc))
		require.NoError(t, setAppImage(context.Background(), &app,
			image.NewFromIdentifier("nginx=nginx:1.1.0"), wbc, im))

		originalData := []byte("image:\n  name: nginx\n  tag: 1.0.0\n")
		yaml, err := marshalParamsOverride(context.Background(), &ApplicationImages{
			Application:     app,
			Images:          ImageList{im},
			WriteBackConfig: wbc,
		}, originalData)
		require.NoError(t, err)
		assert.Equal(t, "image:\n  name: nginx\n  tag: 1.1.0\n", string(yaml))
	})

	t.Run("No image-name written for helmvalues write-back-target when only image-tag is set", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "image.name",
								Value:       "nginx",
								ForceString: true,
							},
							{
								Name:        "image.tag",
								Value:       "v1.0.0",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:v0.0.0",
					},
				},
			},
		}

		originalData := []byte(`random: yaml`)
		im := NewImage(
			image.NewFromIdentifier("nginx"))
		im.HelmImageTag = "image.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Target: "./test-values.yaml",
			},
		}

		yaml, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.Contains(t, string(yaml), "tag: v1.0.0")
		assert.NotContains(t, string(yaml), "name:")
	})

	t.Run("Image-name value not found uses fallback from ContainerImage", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "image.name",
								Value:       "nginx",
								ForceString: true,
							},
							{
								Name:        "image.tag",
								Value:       "v1.0.0",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:v0.0.0",
					},
				},
			},
		}

		originalData := []byte(`random: yaml`)
		im := NewImage(
			image.NewFromIdentifier("nginx:v1.2.3"))
		im.HelmImageName = "wrongimage.name"
		im.HelmImageTag = "image.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Target: "./test-values.yaml",
			},
		}

		// With the fallback fix, marshalParamsOverride should succeed using ContainerImage data
		result, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		assert.NoError(t, err)
		// The image name should be pulled from ContainerImage.GetFullNameWithoutTag()
		assert.Contains(t, string(result), "wrongimage")
		assert.Contains(t, string(result), "nginx")
	})

	t.Run("Image-tag value not found uses fallback from ContainerImage", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "image.name",
								Value:       "nginx",
								ForceString: true,
							},
							{
								Name:        "image.tag",
								Value:       "v1.0.0",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:v0.0.0",
					},
				},
			},
		}

		originalData := []byte(`random: yaml`)
		im := NewImage(
			image.NewFromIdentifier("nginx:v1.2.3"))
		im.HelmImageName = "image.name"
		im.HelmImageTag = "wrongimage.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Target: "./test-values.yaml",
			},
		}

		// With the fallback fix, marshalParamsOverride should succeed using ContainerImage data
		// Note: GetImagesAndAliasesFromApplication replaces ContainerImage with the one from app status,
		// so the tag will be v0.0.0 (from Status.Summary.Images) not v1.2.3 (from the original identifier)
		result, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		assert.NoError(t, err)
		// The image tag key should be created from the helm param name
		assert.Contains(t, string(result), "wrongimage")
		// The tag value comes from ContainerImage.GetTagWithDigest() after aliasing, which is v0.0.0
		assert.Contains(t, string(result), "v0.0.0")
	})

	t.Run("Invalid parameters merge for Helm source with Helm values file", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "image.name",
								Value:       "nginx",
								ForceString: true,
							},
							{
								Name:        "image.tag",
								Value:       "v1.0.0",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:v0.0.0",
					},
				},
			},
		}

		originalData := []byte(`random content`)
		im := NewImage(
			image.NewFromIdentifier("nginx"))
		im.HelmImageName = "image.name"
		im.HelmImageTag = "image.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackGit,
				Target: "./test-values.yaml",
			},
		}

		_, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		assert.Error(t, err)
	})

	t.Run("Nil source merge for Helm source with Helm values file", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "image.name",
								Value:       "nginx",
								ForceString: true,
							},
							{
								Name:        "image.tag",
								Value:       "v1.0.0",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:v0.0.0",
					},
				},
			},
		}
		im := NewImage(
			image.NewFromIdentifier("nginx"))
		im.HelmImageName = "image.name"
		im.HelmImageTag = "image.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackGit,
				Target: "./test-values.yaml",
			},
		}
		_, err := marshalParamsOverride(context.Background(), applicationImages, nil)
		assert.NoError(t, err)
	})

	t.Run("Unknown source", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Kustomize: &v1alpha1.ApplicationSourceKustomize{
						Images: v1alpha1.KustomizeImages{
							"foo",
							"bar",
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeDirectory,
			},
		}

		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{},
		}

		_, err := marshalParamsOverride(context.Background(), applicationImages, nil)
		assert.Error(t, err)
	})

	t.Run("Whitespace only values file from helm source does not cause error", func(t *testing.T) {
		expected := `
# auto generated by argocd image updater

nginx:
  image:
    tag: v1.0.0
    name: nginx
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
				Annotations: map[string]string{
					"argocd-image-updater.argoproj.io/image-list":            "nginx=nginx, redis=redis",
					"argocd-image-updater.argoproj.io/write-back-method":     "git",
					"argocd-image-updater.argoproj.io/write-back-target":     "helmvalues:./test-values.yaml",
					"argocd-image-updater.argoproj.io/nginx.helm.image-name": "nginx.image.name",
					"argocd-image-updater.argoproj.io/nginx.helm.image-tag":  "nginx.image.tag",
				},
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: []v1alpha1.ApplicationSource{
					{
						Chart: "my-app",
						Helm: &v1alpha1.ApplicationSourceHelm{
							ReleaseName: "my-app",
							ValueFiles:  []string{"$values/some/dir/values.yaml"},
							Parameters: []v1alpha1.HelmParameter{
								{
									Name:        "nginx.image.name",
									Value:       "nginx",
									ForceString: true,
								},
								{
									Name:        "nginx.image.tag",
									Value:       "v1.0.0",
									ForceString: true,
								},
							},
						},
						RepoURL:        "https://example.com/example",
						TargetRevision: "main",
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeHelm,
					"",
				},
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:v0.0.0",
					},
				},
			},
		}

		originalData := []byte(`
`)
		im := NewImage(image.NewFromIdentifier("nginx"))
		im.ImageAlias = "nginx"
		im.HelmImageName = "nginx.image.name"
		im.HelmImageTag = "nginx.image.tag"

		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Target: "./test-values.yaml",
			},
		}
		yaml, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yaml)
		assert.Equal(t, strings.TrimSpace(strings.ReplaceAll(expected, "\t", "  ")), strings.TrimSpace(string(yaml)))
	})

	t.Run("Original data with short form image name and long form in new - should convert to short form", func(t *testing.T) {
		expected := `
image:
  registry: docker.io
  name: bitnami/nginx
  tag: v1.0.0
replicas: 1
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "image.name",
								Value:       "docker.io/bitnami/nginx",
								ForceString: true,
							},
							{
								Name:        "image.tag",
								Value:       "v1.0.0",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:v0.0.0",
					},
				},
			},
		}

		// Original has short form - should convert long form to short form
		originalData := []byte(`
image:
  registry: docker.io
  name: bitnami/nginx
  tag: v0.0.0
replicas: 1
`)
		im := NewImage(image.NewFromIdentifier("nginx"))
		im.ImageAlias = "nginx"
		im.HelmImageName = "image.name"
		im.HelmImageTag = "image.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackGit,
				Target: "./test-values.yaml",
			},
		}

		yamlOutput, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yamlOutput)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(yamlOutput)))
	})

	t.Run("Original data with long form image name - should use long form", func(t *testing.T) {
		expected := `
image:
  name: docker.io/bitnami/nginx
  tag: v1.0.0
replicas: 1
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "image.name",
								Value:       "docker.io/bitnami/nginx",
								ForceString: true,
							},
							{
								Name:        "image.tag",
								Value:       "v1.0.0",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:v0.0.0",
					},
				},
			},
		}

		// Original has long form - should keep long form
		originalData := []byte(`
image:
  name: docker.io/bitnami/nginx
  tag: v0.0.0
replicas: 1
`)
		im := NewImage(image.NewFromIdentifier("nginx"))
		im.ImageAlias = "nginx"
		im.HelmImageName = "image.name"
		im.HelmImageTag = "image.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackGit,
				Target: "./test-values.yaml",
			},
		}

		yamlOutput, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yamlOutput)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(yamlOutput)))
	})

	t.Run("Non-empty original data with short form in original and short form in new - should use short form", func(t *testing.T) {
		expected := `
image:
  registry: docker.io
  name: bitnami/nginx
  tag: v1.0.0
replicas: 1
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "image.name",
								Value:       "bitnami/nginx",
								ForceString: true,
							},
							{
								Name:        "image.tag",
								Value:       "v1.0.0",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:v0.0.0",
					},
				},
			},
		}

		// Original has short form and new has short form - should use short form
		originalData := []byte(`
image:
  registry: docker.io
  name: bitnami/nginx
  tag: v0.0.0
replicas: 1
`)
		im := NewImage(image.NewFromIdentifier("nginx"))
		im.ImageAlias = "nginx"
		im.HelmImageName = "image.name"
		im.HelmImageTag = "image.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackGit,
				Target: "./test-values.yaml",
			},
		}

		yamlOutput, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, yamlOutput)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(yamlOutput)))
	})

	// Bug scenario:
	// - Multi-source app has both a Kustomize source and a Helm source
	// - Status.SourceTypes lists Kustomize first (e.g., [Kustomize, Helm])
	// - User configures write-back to target a Helm values file (e.g., "charts/values.yaml")
	// - Without fix: getApplicationSourceType returns Kustomize (first in SourceTypes),
	//   causing marshalParamsOverride to generate Kustomize output instead of Helm values
	// - With fix: getApplicationSourceType correctly returns Helm (based on .yaml target),
	//   and marshalParamsOverride generates the correct Helm values output
	t.Run("Multi-source app with Kustomize and Helm should generate Helm values output when WriteBackTarget is helm values file", func(t *testing.T) {
		expected := `
image:
  name: docker.io/myorg/myapp
  tag: v1.0.0
replicas: 3
`
		// Multi-source application with BOTH Kustomize and Helm sources
		// Kustomize source is listed FIRST in both Spec.Sources and Status.SourceTypes
		// to trigger the bug where getApplicationSourceType would return Kustomize
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "multi-source-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					// Kustomize source listed FIRST
					v1alpha1.ApplicationSource{
						RepoURL: "https://github.com/example/kustomize-repo",
						Path:    "overlays/production",
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"some-other-image:1.0.0",
							},
						},
					},
					// Helm source listed SECOND
					v1alpha1.ApplicationSource{
						RepoURL: "https://github.com/example/helm-repo",
						Path:    "charts/myapp",
						Helm: &v1alpha1.ApplicationSourceHelm{
							Parameters: []v1alpha1.HelmParameter{
								{
									Name:        "image.name",
									Value:       "docker.io/myorg/myapp",
									ForceString: true,
								},
								{
									Name:        "image.tag",
									Value:       "v1.0.0",
									ForceString: true,
								},
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				// Kustomize is listed FIRST in SourceTypes - this triggers the bug
				// Without the fix, getApplicationSourceType iterates through SourceTypes
				// and returns the first match (Kustomize), ignoring the write-back target
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeKustomize,
					v1alpha1.ApplicationSourceTypeHelm,
				},
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"docker.io/myorg/myapp:v1.0.0",
						"some-other-image:1.0.0",
					},
				},
			},
		}

		// Original helm values file content
		originalData := []byte(`
image:
  name: docker.io/myorg/myapp
  tag: v0.9.0
replicas: 3
`)

		im := NewImage(image.NewFromIdentifier("myapp=docker.io/myorg/myapp"))
		im.ImageAlias = "myapp"
		im.HelmImageName = "image.name"
		im.HelmImageTag = "image.tag"

		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			// WriteBackConfig targeting a Helm values file (.yaml extension)
			// The fix checks if Target ends with .yaml/.yml and returns Helm type
			WriteBackConfig: &WriteBackConfig{
				Method:    WriteBackGit,
				Target:    "charts/myapp/values.yaml",
				GitRepo:   "https://github.com/example/helm-repo",
				GitBranch: "main",
			},
		}

		yamlOutput, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err, "marshalParamsOverride should succeed for multi-source app with Helm write-back target")
		assert.NotEmpty(t, yamlOutput, "Should generate non-empty YAML output")

		// Verify the output is Helm values format (not Kustomize format)
		// If the bug is present, the output would be Kustomize format with "kustomize:" key
		assert.NotContains(t, string(yamlOutput), "kustomize:",
			"Output should NOT contain 'kustomize:' key - this indicates the bug where "+
				"Kustomize source was incorrectly selected based on SourceTypes order")

		// Verify the output contains the expected Helm values
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(yamlOutput)),
			"Output should be valid Helm values YAML with updated image tag. "+
				"If this fails, the image updater incorrectly identified the source type.")
	})

	t.Run("Multi-source app should generate Kustomize output when KustomizeBase is set even if Helm is first in SourceTypes", func(t *testing.T) {
		expected := `
kustomize:
  images:
  - docker.io/myorg/myapp:v1.0.0
`
		// Multi-source application with Helm source listed FIRST in SourceTypes
		// to verify that KustomizeBase correctly overrides SourceTypes order
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "multi-source-app-kustomize",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{
				Sources: v1alpha1.ApplicationSources{
					// Helm source listed FIRST
					v1alpha1.ApplicationSource{
						RepoURL: "https://github.com/example/helm-repo",
						Path:    "charts/myapp",
						Helm: &v1alpha1.ApplicationSourceHelm{
							Parameters: []v1alpha1.HelmParameter{
								{
									Name:  "image.tag",
									Value: "v1.0.0",
								},
							},
						},
					},
					// Kustomize source listed SECOND
					v1alpha1.ApplicationSource{
						RepoURL: "https://github.com/example/kustomize-repo",
						Path:    "overlays/production",
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"docker.io/myorg/myapp:v1.0.0",
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				// Helm is listed FIRST in SourceTypes
				SourceTypes: []v1alpha1.ApplicationSourceType{
					v1alpha1.ApplicationSourceTypeHelm,
					v1alpha1.ApplicationSourceTypeKustomize,
				},
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"docker.io/myorg/myapp:v1.0.0",
					},
				},
			},
		}

		// Original kustomize override file content
		originalData := []byte(`
kustomize:
  images:
  - docker.io/myorg/myapp:v0.9.0
`)

		im := NewImage(image.NewFromIdentifier("myapp=docker.io/myorg/myapp"))
		im.ImageAlias = "myapp"

		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			// WriteBackConfig with KustomizeBase should force Kustomize type
			WriteBackConfig: &WriteBackConfig{
				Method:        WriteBackGit,
				KustomizeBase: "overlays/production",
			},
		}

		yamlOutput, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err, "marshalParamsOverride should succeed for multi-source app with Kustomize write-back")
		assert.NotEmpty(t, yamlOutput, "Should generate non-empty YAML output")

		// Verify the output is Kustomize format (not Helm values format)
		assert.Contains(t, string(yamlOutput), "kustomize:",
			"Output should contain 'kustomize:' key for Kustomize write-back")

		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(yamlOutput)),
			"Output should be valid Kustomize override YAML with updated image")
	})

	t.Run("Empty target tag should not override existing helm tag", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "image.name",
								Value:       "nginx",
								ForceString: true,
							},
							{
								Name:        "image.tag",
								Value:       "",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:",
					},
				},
			},
		}

		originalData := []byte(`
image.name: nginx
image.tag: v1.0.0
replicas: 1
`)
		im := NewImage(
			image.NewFromIdentifier("nginx"))
		im.HelmImageName = "image.name"
		im.HelmImageTag = "image.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Target: "./test-values.yaml",
			},
		}

		override, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, override)

		var out map[string]any
		err = yaml.Unmarshal(override, &out)
		require.NoError(t, err)

		val, ok := out["image.tag"]
		require.True(t, ok, "expected key %s to still exist", "image.tag")
		assert.Equal(t, "v1.0.0", val)
	})

	t.Run("Empty target tag should not override a non existing helm tag", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{
								Name:        "image.name",
								Value:       "nginx",
								ForceString: true,
							},
							{
								Name:        "image.tag",
								Value:       "",
								ForceString: true,
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{
						"nginx:",
					},
				},
			},
		}

		originalData := []byte(`
image.name: nginx
replicas: 1
`)
		im := NewImage(
			image.NewFromIdentifier("nginx"))
		im.HelmImageName = "image.name"
		im.HelmImageTag = "image.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Target: "./test-values.yaml",
			},
		}

		override, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.NotEmpty(t, override)

		var out map[string]any
		err = yaml.Unmarshal(override, &out)
		require.NoError(t, err)
		_, ok := out["image.tag"]
		require.False(t, ok, "expected key %s to be absent", "image.tag")
	})

	t.Run("SourceHydrator app with nil Helm writes custom values file via fallback", func(t *testing.T) {
		expected := `
# auto generated by argocd image updater

image:
  tag: v0.0.0
  name: nginx
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "hydrator-app"},
			Spec: v1alpha1.ApplicationSpec{
				SourceHydrator: &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeDirectory,
				Summary:    v1alpha1.ApplicationSummary{Images: []string{"nginx:v0.0.0"}},
			},
		}
		im := NewImage(image.NewFromIdentifier("nginx"))
		im.HelmImageName = "image.name"
		im.HelmImageTag = "image.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackGit,
				Target: "./values.yaml",
			},
		}

		yamlOutput, err := marshalParamsOverride(context.Background(), applicationImages, nil)
		require.NoError(t, err)
		assert.NotEmpty(t, yamlOutput)
		assert.Equal(t, strings.TrimSpace(strings.ReplaceAll(expected, "\t", "  ")), strings.TrimSpace(string(yamlOutput)))
	})

	t.Run("SourceHydrator app with Helm in DrySource writes default override file", func(t *testing.T) {
		expected := `
helm:
  parameters:
  - name: image.name
    value: nginx
    forcestring: true
  - name: image.tag
    value: v1.0.0
    forcestring: true
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "hydrator-app"},
			Spec: v1alpha1.ApplicationSpec{
				SourceHydrator: &v1alpha1.SourceHydrator{
					DrySource: v1alpha1.DrySource{
						Helm: &v1alpha1.ApplicationSourceHelm{
							Parameters: []v1alpha1.HelmParameter{
								{Name: "image.name", Value: "nginx", ForceString: true},
								{Name: "image.tag", Value: "v1.0.0", ForceString: true},
							},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{SourceType: v1alpha1.ApplicationSourceTypeDirectory},
		}
		im := NewImage(image.NewFromIdentifier("nginx"))
		im.HelmImageName = "image.name"
		im.HelmImageTag = "image.tag"
		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackGit,
				Target: ".argocd-source-hydrator-app.yaml",
			},
		}

		yamlOutput, err := marshalParamsOverride(context.Background(), applicationImages, nil)
		require.NoError(t, err)
		assert.NotEmpty(t, yamlOutput)
		assert.Equal(t, strings.TrimSpace(strings.ReplaceAll(expected, "\t", "  ")), strings.TrimSpace(string(yamlOutput)))
	})

	t.Run("Plugin app with git write-back produces Helm values output", func(t *testing.T) {
		// A Plugin (e.g. helmfile) app should be treated as Helm when wbc.Method == WriteBackGit,
		// so marshalParamsOverride should produce Helm parameter override YAML.
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "helmfile-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL: "https://github.com/example/helmfile-repo",
					Path:    "k8s/apps/my-app",
					Plugin:  &v1alpha1.ApplicationSourcePlugin{},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"myregistry/myapp:v0.9.0"},
				},
			},
		}

		im := NewImage(image.NewFromIdentifier("myapp=myregistry/myapp"))
		im.HelmImageName = "image.name"
		im.HelmImageTag = "image.tag"

		applicationImages := &ApplicationImages{
			Application: app,
			Images:      ImageList{im},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackGit,
				Target: "k8s/apps/my-app/.argocd-source-helmfile-app.yaml",
			},
		}

		// SetHelmImage must be called before marshalParamsOverride so the in-memory
		// app.Spec.Source.Helm is populated — this mirrors UpdateApplication's flow.
		newImg := image.NewFromIdentifier("myregistry/myapp:v1.0.0")
		err := SetHelmImage(context.Background(), &applicationImages.Application, newImg, applicationImages.WriteBackConfig, im)
		require.NoError(t, err)

		yamlOutput, err := marshalParamsOverride(context.Background(), applicationImages, nil)
		require.NoError(t, err)
		assert.NotEmpty(t, yamlOutput)

		// Verify it's Helm format (has "helm:" key, not "kustomize:")
		outputStr := string(yamlOutput)
		assert.Contains(t, outputStr, "image.tag")
		assert.Contains(t, outputStr, "v1.0.0")
		assert.NotContains(t, outputStr, "kustomize:")
		assert.Contains(t, outputStr, "helm:")
	})
}

func Test_GetHelmValue(t *testing.T) {
	t.Run("Get nested path value", func(t *testing.T) {
		inputData := []byte(`
image:
  attributes:
    name: repo-name
    tag: v1.0.0
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		value, err := getHelmValue(&input, "image.attributes.tag")
		require.NoError(t, err)
		assert.Equal(t, "v1.0.0", value)
	})

	t.Run("Get literal key with dots", func(t *testing.T) {
		inputData := []byte(`image.attributes.tag: v1.0.0`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		value, err := getHelmValue(&input, "image.attributes.tag")
		require.NoError(t, err)
		assert.Equal(t, "v1.0.0", value)
	})

	t.Run("Get root level key", func(t *testing.T) {
		inputData := []byte(`
name: repo-name
tag: v1.0.0
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		value, err := getHelmValue(&input, "name")
		require.NoError(t, err)
		assert.Equal(t, "repo-name", value)
	})

	t.Run("Get nested path when literal key also exists", func(t *testing.T) {
		inputData := []byte(`
image:
  attributes:
    tag: nested-value
image.attributes.tag: literal-value
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		// Should prefer nested path
		value, err := getHelmValue(&input, "image.attributes.tag")
		require.NoError(t, err)
		assert.Equal(t, "nested-value", value)
	})

	t.Run("Get literal key when nested path doesn't exist", func(t *testing.T) {
		inputData := []byte(`
image.attributes.tag: literal-value
other:
  field: value
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		value, err := getHelmValue(&input, "image.attributes.tag")
		require.NoError(t, err)
		assert.Equal(t, "literal-value", value)
	})

	t.Run("Get value from alias node", func(t *testing.T) {
		inputData := []byte(`
image:
  attributes: &attrs
    name: repo-name
    tag: v1.0.0
other:
  attributes: *attrs
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		value, err := getHelmValue(&input, "other.attributes.tag")
		require.NoError(t, err)
		assert.Equal(t, "v1.0.0", value)
	})

	t.Run("Get value from array with index", func(t *testing.T) {
		inputData := []byte(`
images:
  - name: image1
    tag: v1.0.0
  - name: image2
    tag: v2.0.0
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		value, err := getHelmValue(&input, "images[1].tag")
		require.NoError(t, err)
		assert.Equal(t, "v2.0.0", value)
	})

	t.Run("Key not found returns error", func(t *testing.T) {
		inputData := []byte(`
image:
  attributes:
    name: repo-name
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		_, err = getHelmValue(&input, "image.attributes.tag")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})

	t.Run("Empty document node returns error", func(t *testing.T) {
		input := yaml.Node{
			Kind: yaml.DocumentNode,
		}

		_, err := getHelmValue(&input, "key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty document node")
	})

	t.Run("Invalid root type returns error", func(t *testing.T) {
		input := yaml.Node{
			Kind:  yaml.ScalarNode,
			Value: "not-a-map",
		}

		_, err := getHelmValue(&input, "key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected type")
	})

	t.Run("Literal key found but not scalar returns error", func(t *testing.T) {
		inputData := []byte(`
image.attributes.tag:
  nested: value
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		_, err = getHelmValue(&input, "image.attributes.tag")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a scalar value")
	})

	t.Run("Deep nested path", func(t *testing.T) {
		inputData := []byte(`
level1:
  level2:
    level3:
      level4:
        value: deep-value
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		value, err := getHelmValue(&input, "level1.level2.level3.level4.value")
		require.NoError(t, err)
		assert.Equal(t, "deep-value", value)
	})

	t.Run("Nested path with non-scalar final value falls back to literal", func(t *testing.T) {
		inputData := []byte(`
image:
  attributes: value-not-nested
image.attributes.tag: literal-value
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		// When image.attributes is a scalar (not a map), nested path fails
		// Should fall back to literal key if it exists
		value, err := getHelmValue(&input, "image.attributes.tag")
		require.NoError(t, err)
		assert.Equal(t, "literal-value", value)
	})
}

func Test_SetHelmValue(t *testing.T) {
	t.Run("Update existing Key", func(t *testing.T) {
		expected := `
image:
  attributes:
    name: repo-name
    tag: v2.0.0
`

		inputData := []byte(`
image:
  attributes:
    name: repo-name
    tag: v1.0.0
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "image.attributes.tag"
		value := "v2.0.0"

		err = setHelmValue(&input, key, value)
		require.NoError(t, err)

		output, err := marshalWithIndent(&input, defaultIndent, nil)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(output)))
	})

	t.Run("Update Key with dots", func(t *testing.T) {
		expected := `image.attributes.tag: v2.0.0`

		inputData := []byte(`image.attributes.tag: v1.0.0`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "image.attributes.tag"
		value := "v2.0.0"

		err = setHelmValue(&input, key, value)
		require.NoError(t, err)

		output, err := marshalWithIndent(&input, defaultIndent, nil)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(output)))
	})

	t.Run("Key not found", func(t *testing.T) {
		expected := `
image:
  attributes:
    name: repo-name
    tag: v2.0.0
`

		inputData := []byte(`
image:
  attributes:
    name: repo-name
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "image.attributes.tag"
		value := "v2.0.0"

		err = setHelmValue(&input, key, value)
		require.NoError(t, err)

		output, err := marshalWithIndent(&input, defaultIndent, nil)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(output)))
	})

	t.Run("Root key not found", func(t *testing.T) {
		expected := `
name: repo-name
tag: v2.0.0
`

		inputData := []byte(`name: repo-name`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "tag"
		value := "v2.0.0"

		err = setHelmValue(&input, key, value)
		require.NoError(t, err)

		output, err := marshalWithIndent(&input, defaultIndent, nil)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(output)))
	})

	t.Run("Empty values with deep key", func(t *testing.T) {
		// this uses inline syntax because the input data
		// needed is an empty map, which can only be expressed as {}.
		expected := `{image: {attributes: {tag: v2.0.0}}}`

		inputData := []byte(`{}`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "image.attributes.tag"
		value := "v2.0.0"

		err = setHelmValue(&input, key, value)
		require.NoError(t, err)

		output, err := marshalWithIndent(&input, defaultIndent, nil)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(output)))
	})

	t.Run("Unexpected type for key", func(t *testing.T) {
		inputData := []byte(`
image:
  attributes: v1.0.0
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "image.attributes.tag"
		value := "v2.0.0"

		err = setHelmValue(&input, key, value)
		assert.Error(t, err)
		assert.Equal(t, "unexpected type ScalarNode for key attributes", err.Error())
	})

	t.Run("Aliases, comments, and multiline strings are preserved", func(t *testing.T) {
		expected := `
image:
  attributes:
    name: &repo repo-name
    tag: v2.0.0
    # this is a comment
    multiline: |
      one
      two
      three
    alias: *repo
`

		inputData := []byte(`
image:
  attributes:
    name: &repo repo-name
    tag: v1.0.0
    # this is a comment
    multiline: |
      one
      two
      three
    alias: *repo
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "image.attributes.tag"
		value := "v2.0.0"

		err = setHelmValue(&input, key, value)
		require.NoError(t, err)

		output, err := marshalWithIndent(&input, defaultIndent, nil)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(output)))
	})

	t.Run("Aliases to mappings are followed", func(t *testing.T) {
		expected := `
global:
  attributes: &attrs
    name: &repo repo-name
    tag: v2.0.0
image:
  attributes: *attrs
`

		inputData := []byte(`
global:
  attributes: &attrs
    name: &repo repo-name
    tag: v1.0.0
image:
  attributes: *attrs
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "image.attributes.tag"
		value := "v2.0.0"

		err = setHelmValue(&input, key, value)
		require.NoError(t, err)

		output, err := marshalWithIndent(&input, defaultIndent, nil)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(output)))
	})

	t.Run("Aliases to scalars are followed", func(t *testing.T) {
		expected := `
image:
  attributes:
    name: repo-name
    version: &ver v2.0.0
    tag: *ver
`

		inputData := []byte(`
image:
  attributes:
    name: repo-name
    version: &ver v1.0.0
    tag: *ver
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "image.attributes.tag"
		value := "v2.0.0"

		err = setHelmValue(&input, key, value)
		require.NoError(t, err)

		output, err := marshalWithIndent(&input, defaultIndent, nil)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(output)))
	})

	t.Run("yaml list is correctly parsed", func(t *testing.T) {
		expected := `
images:
- name: image-1
  attributes:
    name: repo-name
    tag: 2.0.0
`

		inputData := []byte(`
images:
- name: image-1
  attributes:
    name: repo-name
    tag: 1.0.0
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "images[0].attributes.tag"
		value := "2.0.0"

		err = setHelmValue(&input, key, value)
		require.NoError(t, err)

		output, err := marshalWithIndent(&input, defaultIndent, nil)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(output)))
	})

	t.Run("yaml list is correctly parsed when multiple values", func(t *testing.T) {
		expected := `
images:
- name: image-1
  attributes:
    name: repo-name
    tag: 1.0.0
- name: image-2
  attributes:
    name: repo-name
    tag: 2.0.0
`

		inputData := []byte(`
images:
- name: image-1
  attributes:
    name: repo-name
    tag: 1.0.0
- name: image-2
  attributes:
    name: repo-name
    tag: 1.0.0
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "images[1].attributes.tag"
		value := "2.0.0"

		err = setHelmValue(&input, key, value)
		require.NoError(t, err)

		output, err := marshalWithIndent(&input, defaultIndent, nil)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(output)))
	})

	t.Run("yaml list is correctly parsed when inside map", func(t *testing.T) {
		expected := `
extraContainers:
  images:
  - name: image-1
    attributes:
      name: repo-name
      tag: 2.0.0
`

		inputData := []byte(`
extraContainers:
  images:
  - name: image-1
    attributes:
      name: repo-name
      tag: 1.0.0
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "extraContainers.images[0].attributes.tag"
		value := "2.0.0"

		err = setHelmValue(&input, key, value)
		require.NoError(t, err)

		output, err := marshalWithIndent(&input, defaultIndent, nil)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(output)))
	})

	t.Run("yaml list is correctly parsed when list name contains digits", func(t *testing.T) {
		expected := `
extraContainers:
  images123:
  - name: image-1
    attributes:
      name: repo-name
      tag: 2.0.0
`

		inputData := []byte(`
extraContainers:
  images123:
  - name: image-1
    attributes:
      name: repo-name
      tag: 1.0.0
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "extraContainers.images123[0].attributes.tag"
		value := "2.0.0"

		err = setHelmValue(&input, key, value)
		require.NoError(t, err)

		output, err := marshalWithIndent(&input, defaultIndent, nil)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(output)))
	})

	t.Run("id for yaml list is lower than 0", func(t *testing.T) {
		inputData := []byte(`
images:
- name: image-1
  attributes:
    name: repo-name
    tag: 1.0.0
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "images[-1].attributes.tag"
		value := "2.0.0"

		err = setHelmValue(&input, key, value)

		require.Error(t, err)
		assert.Equal(t, "id -1 is out of range [0, 1)", err.Error())
	})

	t.Run("id for yaml list is greater than length of list", func(t *testing.T) {
		inputData := []byte(`
images:
- name: image-1
  attributes:
    name: repo-name
    tag: 1.0.0
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "images[1].attributes.tag"
		value := "2.0.0"

		err = setHelmValue(&input, key, value)

		require.Error(t, err)
		assert.Equal(t, "id 1 is out of range [0, 1)", err.Error())
	})

	t.Run("id for YAML list is not a valid integer", func(t *testing.T) {
		inputData := []byte(`
images:
- name: image-1
  attributes:
    name: repo-name
    tag: 1.0.0
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "images[invalid].attributes.tag"
		value := "2.0.0"

		err = setHelmValue(&input, key, value)

		require.Error(t, err)
		assert.Equal(t, "id \"invalid\" in yaml array must match pattern ^(.*)\\[(.*)\\]$", err.Error())
	})

	t.Run("no id for yaml list given", func(t *testing.T) {
		inputData := []byte(`
images:
- name: image-1
  attributes:
    name: repo-name
    tag: 1.0.0
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "images.attributes.tag"
		value := "2.0.0"

		err = setHelmValue(&input, key, value)

		require.Error(t, err)
		assert.Equal(t, "no id provided for yaml array \"images\"", err.Error())
	})

	t.Run("id given when node is not an yaml list", func(t *testing.T) {
		inputData := []byte(`
image:
  attributes:
    name: repo-name
    tag: 1.0.0
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "image[0].attributes.tag"
		value := "2.0.0"

		err = setHelmValue(&input, key, value)

		require.Error(t, err)
		assert.Equal(t, "id 0 provided when \"image\" is not an yaml array", err.Error())
	})

	t.Run("invalid id given when node is not an yaml list", func(t *testing.T) {
		inputData := []byte(`
image:
  attributes:
    name: repo-name
    tag: 1.0.0
`)
		input := yaml.Node{}
		err := yaml.Unmarshal(inputData, &input)
		require.NoError(t, err)

		key := "image[invalid].attributes.tag"
		value := "2.0.0"

		err = setHelmValue(&input, key, value)

		require.Error(t, err)
		assert.Equal(t, "id \"invalid\" in yaml array must match pattern ^(.*)\\[(.*)\\]$", err.Error())
	})
}

func Test_GetWriteBackConfig(t *testing.T) {
	t.Run("Valid write-back config - git", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
		require.NoError(t, err)
		require.NotNil(t, wbc)
		assert.Equal(t, wbc.Method, WriteBackGit)
		assert.Equal(t, "mybranch", wbc.GitBranch)
		assert.Equal(t, "mytargetbranch", wbc.GitWriteBranch)
	})

	t.Run("Valid git branch name determiniation - write branch only", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
				},
			},
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch: new(":mytargetbranch"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
		require.NoError(t, err)
		require.NotNil(t, wbc)
		assert.Equal(t, "", wbc.GitBranch)
		assert.Equal(t, "mytargetbranch", wbc.GitWriteBranch)
	})

	t.Run("Valid git branch name determiniation - base branch only", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
				},
			},
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
		require.NoError(t, err)
		require.NotNil(t, wbc)
		assert.Equal(t, "mybranch", wbc.GitBranch)
		assert.Equal(t, "", wbc.GitWriteBranch)
	})

	t.Run("Valid write-back config - argocd", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("argocd"),
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
		require.NoError(t, err)
		require.NotNil(t, wbc)
		assert.Equal(t, wbc.Method, WriteBackApplication)
	})

	t.Run("kustomization write-back config", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Path:           "config/foo",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch:          new("mybranch:mytargetbranch"),
				WriteBackTarget: new("kustomization:../bar"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
		require.NoError(t, err)
		require.NotNil(t, wbc)
		assert.Equal(t, wbc.Method, WriteBackGit)
		assert.Equal(t, wbc.KustomizeBase, "config/bar")
	})

	t.Run("helmvalues write-back config with relative path", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Path:           "config/foo",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
			},
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch:          new("mybranch:mytargetbranch"),
				WriteBackTarget: new("helmvalues:../bar/values.yaml"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
		require.NoError(t, err)
		require.NotNil(t, wbc)
		assert.Equal(t, wbc.Method, WriteBackGit)
		assert.Equal(t, wbc.Target, "config/bar/values.yaml")
	})

	t.Run("helmvalues write-back config without path", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Path:           "config/foo",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
			},
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch:          new("mybranch:mytargetbranch"),
				WriteBackTarget: new("helmvalues"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
		require.NoError(t, err)
		require.NotNil(t, wbc)
		assert.Equal(t, wbc.Method, WriteBackGit)
		assert.Equal(t, wbc.Target, "config/foo/values.yaml")
	})

	t.Run("helmvalues write-back config with absolute path", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Path:           "config/foo",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
			},
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch:          new("mybranch:mytargetbranch"),
				WriteBackTarget: new("helmvalues:/helm/app/values.yaml"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
		require.NoError(t, err)
		require.NotNil(t, wbc)
		assert.Equal(t, wbc.Method, WriteBackGit)
		assert.Equal(t, wbc.Target, "helm/app/values.yaml")
	})

	t.Run("Plain write back target without kustomize or helm types", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Path:           "config/foo",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
			},
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch:          new("mybranch:mytargetbranch"),
				WriteBackTarget: new("target/folder/app-parameters.yaml"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
		require.NoError(t, err)
		require.NotNil(t, wbc)
		assert.Equal(t, wbc.Method, WriteBackGit)
		assert.Equal(t, wbc.Target, "target/folder/app-parameters.yaml")
	})

	t.Run("Unknown credentials", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Path:           "config/foo",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
			},
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git:error:argocd-image-updater/git-creds"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}

		_, err := newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
		assert.Error(t, err)
	})

	t.Run("Default write-back config - argocd", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("argocd"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
		require.NoError(t, err)
		require.NotNil(t, wbc)
		assert.Equal(t, wbc.Method, WriteBackApplication)
	})

	t.Run("Invalid write-back config - unknown", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("unknown"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
		require.Error(t, err)
		require.Nil(t, wbc)
	})

}

func Test_GetGitCreds(t *testing.T) {
	t.Run("HTTP user creds from a secret", func(t *testing.T) {
		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
		secret := fixture.NewSecret("argocd-image-updater", "git-creds", map[string][]byte{
			"username": []byte("foo"),
			"password": []byte("bar"),
		})
		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeClientsetWithResources(secret),
			},
		}
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "testapp",
				Namespace: "argocd-image-updater",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}
		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git:secret:argocd-image-updater/git-creds"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
		require.NoError(t, err)

		creds, err := wbc.GetCreds(&app)
		require.NoError(t, err)
		require.NotNil(t, creds)
		// Must have HTTPS user creds
		_, ok := creds.(git.HTTPSCreds)
		require.True(t, ok)
	})

	t.Run("HTTP GitHub App creds from a secret", func(t *testing.T) {
		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
		secret := fixture.NewSecret("argocd-image-updater", "git-creds", map[string][]byte{
			"githubAppID":             []byte("12345678"),
			"githubAppInstallationID": []byte("87654321"),
			"githubAppPrivateKey":     []byte("foo"),
		})
		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeClientsetWithResources(secret),
			},
		}
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "testapp",
				Namespace: "argocd-image-updater",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}
		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git:secret:argocd-image-updater/git-creds"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
		require.NoError(t, err)

		creds, err := wbc.GetCreds(&app)
		require.NoError(t, err)
		require.NotNil(t, creds)
		// Must have HTTPS GitHub App creds
		_, ok := creds.(git.GitHubAppCreds)
		require.True(t, ok)

		// invalid secrete data in GitHub App creds
		invalidSecretEntries := []map[string][]byte{
			{ // missing githubAppPrivateKey
				"githubAppID":             []byte("12345678"),
				"githubAppInstallationID": []byte("87654321"),
			}, { // missing githubAppInstallationID
				"githubAppID":         []byte("12345678"),
				"githubAppPrivateKey": []byte("foo"),
			}, { // missing githubAppID
				"githubAppInstallationID": []byte("87654321"),
				"githubAppPrivateKey":     []byte("foo"),
			}, { // ID should be a number
				"githubAppID":             []byte("NaN"),
				"githubAppInstallationID": []byte("87654321"),
				"githubAppPrivateKey":     []byte("foo"),
			}, {
				"githubAppID":             []byte("12345678"),
				"githubAppInstallationID": []byte("NaN"),
				"githubAppPrivateKey":     []byte("foo"),
			},
		}
		for _, secretEntry := range invalidSecretEntries {
			secret = fixture.NewSecret("argocd-image-updater", "git-creds", secretEntry)
			kubeClient = kube.ImageUpdaterKubernetesClient{
				KubeClient: &registryKube.KubernetesClient{
					Clientset: fake.NewFakeClientsetWithResources(secret),
				},
			}
			// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
			settings := &iuapi.WriteBackConfig{
				Method: new("git:secret:argocd-image-updater/git-creds"),
				GitConfig: &iuapi.GitConfig{
					Branch: new("mybranch:mytargetbranch"),
				},
			}

			wbc, err = newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
			require.NoError(t, err)
			_, err = wbc.GetCreds(&app)
			require.Error(t, err)
		}
	})

	t.Run("SSH creds from a secret", func(t *testing.T) {
		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
		secret := fixture.NewSecret("argocd-image-updater", "git-creds", map[string][]byte{
			"sshPrivateKey": []byte("foo"),
		})
		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeClientsetWithResources(secret),
			},
		}
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "testapp",
				Namespace: "argocd-image-updater",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "git@example.com:example",
					TargetRevision: "main",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}
		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git:secret:argocd-image-updater/git-creds"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
		require.NoError(t, err)

		creds, err := wbc.GetCreds(&app)
		require.NoError(t, err)
		require.NotNil(t, creds)
		// Must have SSH creds
		_, ok := creds.(git.SSHCreds)
		require.True(t, ok)
	})

	t.Run("HTTP creds from Argo CD settings", func(t *testing.T) {
		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
		secret := fixture.NewSecret("argocd", "git-creds", map[string][]byte{
			"username": []byte("foo"),
			"password": []byte("bar"),
		})
		repoSecret := fixture.NewSecret("argocd", "repo-https-example-com-example", map[string][]byte{
			"type":     []byte("git"),
			"url":      []byte("https://example.com/example"),
			"username": []byte("foo"),
			"password": []byte("bar"),
		})
		repoSecret.Labels = map[string]string{
			"argocd.argoproj.io/secret-type": "repository",
		}
		fixture.AddPartOfArgoCDLabel(secret, repoSecret)

		clientset := fake.NewFakeClientsetWithResources(secret, repoSecret)
		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: clientset,
				Namespace: "argocd",
			},
		}
		argocdDB := newTestArgoDB(clientset, "argocd")
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}
		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, argocdDB, settings)
		require.NoError(t, err)

		creds, err := wbc.GetCreds(&app)
		require.NoError(t, err)
		require.NotNil(t, creds)
		// Must have HTTPS creds
		_, ok := creds.(git.HTTPSCreds)
		require.True(t, ok)
	})

	t.Run("Invalid fields in secret", func(t *testing.T) {
		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
		secret := fixture.NewSecret("argocd-image-updater", "git-creds", map[string][]byte{
			"sshPrivateKex": []byte("foo"),
		})
		clientset := fake.NewFakeClientsetWithResources(secret)
		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: clientset,
			},
		}
		argocdDB := newTestArgoDB(clientset, "")
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "git@example.com:example",
					TargetRevision: "main",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}
		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, argocdDB, settings)
		require.NoError(t, err)

		creds, err := wbc.GetCreds(&app)
		require.Error(t, err)
		require.Nil(t, creds)
	})

	t.Run("Invalid secret reference", func(t *testing.T) {
		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
		secret := fixture.NewSecret("argocd-image-updater", "git-creds", map[string][]byte{
			"sshPrivateKey": []byte("foo"),
		})
		clientset := fake.NewFakeClientsetWithResources(secret)
		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: clientset,
			},
		}
		argocdDB := newTestArgoDB(clientset, "")
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "git@example.com:example",
					TargetRevision: "main",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}
		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, argocdDB, settings)
		require.NoError(t, err)

		creds, err := wbc.GetCreds(&app)
		require.Error(t, err)
		require.Nil(t, creds)
	})

	t.Run("Secret does not exist", func(t *testing.T) {
		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
		secret := fixture.NewSecret("argocd-image-updater", "git-creds", map[string][]byte{
			"sshPrivateKey": []byte("foo"),
		})
		clientset := fake.NewFakeClientsetWithResources(secret)
		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: clientset,
			},
		}
		argocdDB := newTestArgoDB(clientset, "")
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name: "testapp",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "git@example.com:example",
					TargetRevision: "main",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}
		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, argocdDB, settings)
		require.NoError(t, err)

		creds, err := wbc.GetCreds(&app)
		require.Error(t, err)
		require.Nil(t, creds)
	})

	t.Run("SSH creds from Argo CD settings with Helm Chart repoURL", func(t *testing.T) {
		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
		secret := fixture.NewSecret("argocd-image-updater", "git-creds", map[string][]byte{
			"sshPrivateKey": []byte("foo"),
		})
		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeClientsetWithResources(secret),
			},
		}

		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "testapp",
				Namespace: "argocd-image-updater",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example-helm-repo.com/example",
					TargetRevision: "main",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeKustomize,
			},
		}

		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git:secret:argocd-image-updater/git-creds"),
			GitConfig: &iuapi.GitConfig{
				Branch:     new("mybranch:mytargetbranch"),
				Repository: new("git@github.com:example/example.git"),
			},
		}

		wbc, err := newWBCFromSettings(context.Background(), &app, &kubeClient, nil, settings)
		require.NoError(t, err)
		require.Equal(t, wbc.GitRepo, "git@github.com:example/example.git")

		creds, err := wbc.GetCreds(&app)
		require.NoError(t, err)
		require.NotNil(t, creds)
		// Must have SSH creds
		_, ok := creds.(git.SSHCreds)
		require.True(t, ok)
	})
}

func Test_CommitUpdates(t *testing.T) {
	argoClient := argomock.ArgoCD{}
	argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
	secret := fixture.NewSecret("argocd-image-updater", "git-creds", map[string][]byte{
		"sshPrivateKey": []byte("foo"),
	})
	clientset := fake.NewFakeClientsetWithResources(secret)
	commitTestArgoDB := newTestArgoDB(clientset, "")
	kubeClient := kube.ImageUpdaterKubernetesClient{
		KubeClient: &registryKube.KubernetesClient{
			Clientset: clientset,
		},
	}
	app := v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{
			Name: "testapp",
		},
		Spec: v1alpha1.ApplicationSpec{
			Source: &v1alpha1.ApplicationSource{
				RepoURL:        "git@example.com:example",
				TargetRevision: "main",
			},
		},
		Status: v1alpha1.ApplicationStatus{
			SourceType: v1alpha1.ApplicationSourceTypeKustomize,
		},
	}

	t.Run("Good commit to target revision", func(t *testing.T) {
		gitMock, _, cleanup := mockGit(t)
		defer cleanup()
		gitMock.On("Checkout", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			args.Assert(t, "main", false)
		}).Return(nil)
		gitMock.On("Add", mock.Anything).Return(nil)
		gitMock.On("Commit", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		ctx := context.Background()
		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		// Pass nil settings to test the default target revision fallback
		wbc, err := newWBCFromSettings(ctx, &app, &kubeClient, nil, nil)
		require.NoError(t, err)
		wbc.Method = WriteBackGit
		wbc.GetCreds = func(app *v1alpha1.Application) (git.Creds, error) {
			return git.NopCreds{}, nil
		}
		wbc.GitClient = gitMock

		applicationImages := &ApplicationImages{
			Application:     app,
			Images:          ImageList{},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, nil)
		assert.NoError(t, err)
	})

	t.Run("Good commit to configured branch", func(t *testing.T) {
		gitMock, _, cleanup := mockGit(t)
		defer cleanup()
		gitMock.On("Checkout", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			args.Assert(t, "mybranch", false)
		}).Return(nil)
		gitMock.On("Add", mock.Anything).Return(nil)
		gitMock.On("Commit", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("SymRefToBranch", mock.Anything).Return("mydefaultbranch", nil)

		ctx := context.Background()
		wbc, err := newWBCFromSettings(ctx, &app, &kubeClient, nil, nil)
		require.NoError(t, err)
		wbc.Method = WriteBackGit
		wbc.GetCreds = func(app *v1alpha1.Application) (git.Creds, error) {
			return git.NopCreds{}, nil
		}
		wbc.GitClient = gitMock
		wbc.GitBranch = "mybranch"

		applicationImages := &ApplicationImages{
			Application:     app,
			Images:          ImageList{},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, nil)
		assert.NoError(t, err)
	})

	t.Run("Good commit to default branch", func(t *testing.T) {
		app := app.DeepCopy()
		gitMock, _, cleanup := mockGit(t)
		defer cleanup()
		gitMock.On("Checkout", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			args.Assert(t, "mydefaultbranch", false)
		}).Return(nil)
		gitMock.On("Add", mock.Anything).Return(nil)
		gitMock.On("Commit", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("SymRefToBranch", mock.Anything).Return("mydefaultbranch", nil)

		ctx := context.Background()
		wbc, err := newWBCFromSettings(ctx, app, &kubeClient, nil, nil)
		require.NoError(t, err)
		wbc.Method = WriteBackGit
		wbc.GetCreds = func(app *v1alpha1.Application) (git.Creds, error) {
			return git.NopCreds{}, nil
		}
		require.NoError(t, err)
		wbc.GitClient = gitMock
		app.Spec.Source.TargetRevision = "HEAD"
		wbc.GitBranch = ""

		applicationImages := &ApplicationImages{
			Application:     *app,
			Images:          ImageList{},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, nil)
		assert.NoError(t, err)
	})

	t.Run("Good commit to different than base branch", func(t *testing.T) {
		gitMock, _, cleanup := mockGit(t)
		defer cleanup()
		gitMock.On("Add", mock.Anything).Return(nil)
		gitMock.On("Branch", mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Commit", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("SymRefToBranch", mock.Anything).Return("mydefaultbranch", nil)
		ctx := context.Background()
		wbc, err := newWBCFromSettings(ctx, &app, &kubeClient, nil, nil)
		require.NoError(t, err)
		wbc.Method = WriteBackGit
		wbc.GetCreds = func(app *v1alpha1.Application) (git.Creds, error) {
			return git.NopCreds{}, nil
		}
		require.NoError(t, err)
		wbc.GitClient = gitMock
		wbc.GitBranch = "mydefaultbranch"
		wbc.GitWriteBranch = "image-updater{{range .Images}}-{{.Name}}-{{.NewTag}}{{end}}"

		cl := []ChangeEntry{
			{
				Image:  image.NewFromIdentifier("foo/bar"),
				OldTag: tag.NewImageTag("1.0", time.Now(), ""),
				NewTag: tag.NewImageTag("1.1", time.Now(), ""),
			},
		}
		gitMock.On("Checkout", TemplateBranchName(ctx, wbc.GitWriteBranch, "", "", "", cl), mock.Anything).Return(nil)

		applicationImages := &ApplicationImages{
			Application:     app,
			Images:          ImageList{},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, cl)
		assert.NoError(t, err)
	})

	t.Run("Good commit to helm override", func(t *testing.T) {
		app := app.DeepCopy()
		app.Status.SourceType = "Helm"
		app.Spec.Source.Helm = &v1alpha1.ApplicationSourceHelm{Parameters: []v1alpha1.HelmParameter{
			{Name: "bar", Value: "bar", ForceString: true},
			{Name: "baz", Value: "baz", ForceString: true},
		}}
		gitMock, dir, cleanup := mockGit(t)
		defer cleanup()
		of := filepath.Join(dir, ".argocd-source-testapp.yaml")
		assert.NoError(t, os.WriteFile(of, []byte(`
helm:
  parameters:
  - name: foo
    value: foo
    forcestring: true
`), os.ModePerm))

		gitMock.On("Checkout", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			args.Assert(t, "mydefaultbranch", false)
		}).Return(nil)
		gitMock.On("Add", mock.Anything).Return(nil)
		gitMock.On("Commit", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("SymRefToBranch", mock.Anything).Return("mydefaultbranch", nil)

		ctx := context.Background()
		wbc, err := newWBCFromSettings(ctx, app, &kubeClient, nil, nil)
		wbc.Method = WriteBackGit
		wbc.GetCreds = func(app *v1alpha1.Application) (git.Creds, error) {
			return git.NopCreds{}, nil
		}
		require.NoError(t, err)
		wbc.GitClient = gitMock
		app.Spec.Source.TargetRevision = "HEAD"
		wbc.GitBranch = ""

		trackedImage := NewImage(image.NewFromIdentifier("myalias=nginx"))
		trackedImage.HelmImageName = "bar"
		trackedImage.HelmImageTag = "baz"
		applicationImages := &ApplicationImages{
			Application:     *app,
			Images:          ImageList{trackedImage},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, nil)
		assert.NoError(t, err)
		override, err := os.ReadFile(of)
		assert.NoError(t, err)
		assert.YAMLEq(t, `
helm:
  parameters:
  - name: bar
    value: bar
    forcestring: true
  - name: baz
    value: baz
    forcestring: true
  - name: foo
    value: foo
    forcestring: true
`, string(override))
	})

	t.Run("Good commit to helm override with argocd namespace", func(t *testing.T) {
		kubeClient.KubeClient.Namespace = "argocd"
		app := app.DeepCopy()
		app.Status.SourceType = "Helm"
		app.ObjectMeta.Namespace = "argocd"
		app.Spec.Source.Helm = &v1alpha1.ApplicationSourceHelm{Parameters: []v1alpha1.HelmParameter{
			{Name: "bar", Value: "bar", ForceString: true},
			{Name: "baz", Value: "baz", ForceString: true},
		}}
		gitMock, dir, cleanup := mockGit(t)
		defer cleanup()
		of := filepath.Join(dir, ".argocd-source-testapp.yaml")
		assert.NoError(t, os.WriteFile(of, []byte(`
helm:
  parameters:
  - name: foo
    value: foo
    forcestring: true
`), os.ModePerm))

		gitMock.On("Checkout", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			args.Assert(t, "mydefaultbranch", false)
		}).Return(nil)
		gitMock.On("Add", mock.Anything).Return(nil)
		gitMock.On("Commit", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("SymRefToBranch", mock.Anything).Return("mydefaultbranch", nil)

		ctx := context.Background()
		wbc, err := newWBCFromSettings(ctx, app, &kubeClient, nil, nil)
		wbc.Method = WriteBackGit
		wbc.GetCreds = func(app *v1alpha1.Application) (git.Creds, error) {
			return git.NopCreds{}, nil
		}
		require.NoError(t, err)
		wbc.GitClient = gitMock
		app.Spec.Source.TargetRevision = "HEAD"
		wbc.GitBranch = ""

		trackedImage := NewImage(image.NewFromIdentifier("myalias=nginx"))
		trackedImage.HelmImageName = "bar"
		trackedImage.HelmImageTag = "baz"
		applicationImages := &ApplicationImages{
			Application:     *app,
			Images:          ImageList{trackedImage},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, nil)
		assert.NoError(t, err)
		override, err := os.ReadFile(of)
		assert.NoError(t, err)
		assert.YAMLEq(t, `
helm:
  parameters:
  - name: bar
    value: bar
    forcestring: true
  - name: baz
    value: baz
    forcestring: true
  - name: foo
    value: foo
    forcestring: true
`, string(override))
	})

	t.Run("Good commit to helm override with another namespace", func(t *testing.T) {
		kubeClient.KubeClient.Namespace = "argocd"
		app := app.DeepCopy()
		app.Status.SourceType = "Helm"
		app.ObjectMeta.Namespace = "testNS"
		app.Spec.Source.Helm = &v1alpha1.ApplicationSourceHelm{Parameters: []v1alpha1.HelmParameter{
			{Name: "bar", Value: "bar", ForceString: true},
			{Name: "baz", Value: "baz", ForceString: true},
		}}
		gitMock, dir, cleanup := mockGit(t)
		defer cleanup()
		of := filepath.Join(dir, ".argocd-source-testNS_testapp.yaml")
		assert.NoError(t, os.WriteFile(of, []byte(`
helm:
  parameters:
  - name: foo
    value: foo
    forcestring: true
`), os.ModePerm))

		gitMock.On("Checkout", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			args.Assert(t, "mydefaultbranch", false)
		}).Return(nil)
		gitMock.On("Add", mock.Anything).Return(nil)
		gitMock.On("Commit", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("SymRefToBranch", mock.Anything).Return("mydefaultbranch", nil)

		ctx := context.Background()
		wbc, err := newWBCFromSettings(ctx, app, &kubeClient, nil, nil)
		require.NoError(t, err)
		wbc.Method = WriteBackGit
		wbc.GetCreds = func(app *v1alpha1.Application) (git.Creds, error) {
			return git.NopCreds{}, nil
		}
		wbc.GitClient = gitMock
		app.Spec.Source.TargetRevision = "HEAD"
		wbc.GitBranch = ""

		trackedImage := NewImage(image.NewFromIdentifier("myalias=nginx"))
		trackedImage.HelmImageName = "bar"
		trackedImage.HelmImageTag = "baz"
		applicationImages := &ApplicationImages{
			Application:     *app,
			Images:          ImageList{trackedImage},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, nil)
		assert.NoError(t, err)
		override, err := os.ReadFile(of)
		assert.NoError(t, err)
		assert.YAMLEq(t, `
helm:
  parameters:
  - name: bar
    value: bar
    forcestring: true
  - name: baz
    value: baz
    forcestring: true
  - name: foo
    value: foo
    forcestring: true
`, string(override))
	})

	t.Run("Good commit to kustomization", func(t *testing.T) {
		app := app.DeepCopy()
		app.Spec.Source.Kustomize = &v1alpha1.ApplicationSourceKustomize{Images: v1alpha1.KustomizeImages{"foo=bar", "bar=baz:123"}}
		gitMock, dir, cleanup := mockGit(t)
		defer cleanup()
		kf := filepath.Join(dir, "kustomization.yml")
		assert.NoError(t, os.WriteFile(kf, []byte(`
kind: Kustomization
apiVersion: kustomize.config.k8s.io/v1beta1

replacements: []
`), os.ModePerm))

		gitMock.On("Checkout", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			args.Assert(t, "mydefaultbranch", false)
		}).Return(nil)
		gitMock.On("Add", mock.Anything).Return(nil)
		gitMock.On("Commit", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("SymRefToBranch", mock.Anything).Return("mydefaultbranch", nil)

		ctx := context.Background()
		wbc, err := newWBCFromSettings(ctx, app, &kubeClient, nil, nil)
		require.NoError(t, err)
		wbc.Method = WriteBackGit
		wbc.GetCreds = func(app *v1alpha1.Application) (git.Creds, error) {
			return git.NopCreds{}, nil
		}
		wbc.GitClient = gitMock
		app.Spec.Source.TargetRevision = "HEAD"
		wbc.GitBranch = ""
		// Set the kustomize base for kustomization write-back
		wbc.KustomizeBase = "."

		applicationImages := &ApplicationImages{
			Application:     *app,
			Images:          ImageList{},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, nil)
		assert.NoError(t, err)
		kust, err := os.ReadFile(kf)
		assert.NoError(t, err)
		assert.YAMLEq(t, `
kind: Kustomization
apiVersion: kustomize.config.k8s.io/v1beta1
images:
  - name: foo
    newName: bar
  - name: bar
    newName: baz
    newTag: "123"

replacements: []
`, string(kust))

		// test the merge case too
		app.Spec.Source.Kustomize.Images = v1alpha1.KustomizeImages{"foo:123", "bar=qux"}
		applicationImages = &ApplicationImages{
			Application:     *app,
			Images:          ImageList{},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, nil)
		assert.NoError(t, err)
		kust, err = os.ReadFile(kf)
		assert.NoError(t, err)
		assert.YAMLEq(t, `
kind: Kustomization
apiVersion: kustomize.config.k8s.io/v1beta1
images:
  - name: foo
    newTag: "123"
  - name: bar
    newName: qux

replacements: []
`, string(kust))
	})

	t.Run("Good commit with author information", func(t *testing.T) {
		app := app.DeepCopy()
		gitMock, _, cleanup := mockGit(t)
		defer cleanup()
		gitMock.On("Checkout", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			args.Assert(t, "mydefaultbranch", false)
		}).Return(nil)
		gitMock.On("Add", mock.Anything).Return(nil)
		gitMock.On("Commit", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("SymRefToBranch", mock.Anything).Return("mydefaultbranch", nil)
		gitMock.On("Config", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			args.Assert(t, "someone", "someone@example.com")
		}).Return(nil)

		ctx := context.Background()
		wbc, err := newWBCFromSettings(ctx, app, &kubeClient, nil, nil)
		wbc.Method = WriteBackGit
		wbc.GetCreds = func(app *v1alpha1.Application) (git.Creds, error) {
			return git.NopCreds{}, nil
		}
		require.NoError(t, err)
		wbc.GitClient = gitMock
		app.Spec.Source.TargetRevision = "HEAD"
		wbc.GitBranch = ""
		wbc.GitCommitUser = "someone"
		wbc.GitCommitEmail = "someone@example.com"

		applicationImages := &ApplicationImages{
			Application:     *app,
			Images:          ImageList{},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, nil)
		assert.NoError(t, err)
	})

	t.Run("Cannot set author information", func(t *testing.T) {
		app := app.DeepCopy()
		gitMock := &gitmock.Client{}
		gitMock.On("Init").Return(nil)
		gitMock.On("Root").Return(t.TempDir())
		gitMock.On("ShallowFetch", mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Checkout", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			args.Assert(t, "mydefaultbranch", false)
		}).Return(nil)
		gitMock.On("Add", mock.Anything).Return(nil)
		gitMock.On("Commit", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("SymRefToBranch", mock.Anything).Return("mydefaultbranch", nil)
		gitMock.On("Config", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			args.Assert(t, "someone", "someone@example.com")
		}).Return(fmt.Errorf("could not configure git"))
		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}

		ctx := context.Background()
		wbc, err := newWBCFromSettings(ctx, app, &kubeClient, commitTestArgoDB, settings)
		require.NoError(t, err)
		wbc.GitClient = gitMock
		app.Spec.Source.TargetRevision = "HEAD"
		wbc.GitBranch = ""
		wbc.GitCommitUser = "someone"
		wbc.GitCommitEmail = "someone@example.com"

		applicationImages := &ApplicationImages{
			Application:     *app,
			Images:          ImageList{},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, nil)
		assert.Errorf(t, err, "could not configure git")
	})

	t.Run("Cannot init", func(t *testing.T) {
		gitMock := &gitmock.Client{}
		gitMock.On("Init").Return(fmt.Errorf("cannot init"))
		gitMock.On("ShallowFetch", mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Checkout", mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Commit", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}
		ctx := context.Background()
		wbc, err := newWBCFromSettings(ctx, &app, &kubeClient, commitTestArgoDB, settings)
		require.NoError(t, err)
		wbc.GitClient = gitMock

		applicationImages := &ApplicationImages{
			Application:     app,
			Images:          ImageList{},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, nil)
		assert.Errorf(t, err, "cannot init")
	})

	t.Run("Cannot fetch", func(t *testing.T) {
		gitMock := &gitmock.Client{}
		gitMock.On("Init").Return(nil)
		gitMock.On("ShallowFetch", mock.Anything, mock.Anything).Return(fmt.Errorf("cannot fetch"))
		gitMock.On("Checkout", mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Commit", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}
		ctx := context.Background()
		wbc, err := newWBCFromSettings(ctx, &app, &kubeClient, commitTestArgoDB, settings)
		require.NoError(t, err)
		wbc.GitClient = gitMock

		applicationImages := &ApplicationImages{
			Application:     app,
			Images:          ImageList{},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, nil)
		assert.Errorf(t, err, "cannot init")
	})
	t.Run("Cannot checkout", func(t *testing.T) {
		gitMock := &gitmock.Client{}
		gitMock.On("Init").Return(nil)
		gitMock.On("ShallowFetch", mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Checkout", mock.Anything, mock.Anything).Return(fmt.Errorf("cannot checkout"))
		gitMock.On("Commit", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}
		ctx := context.Background()
		wbc, err := newWBCFromSettings(ctx, &app, &kubeClient, commitTestArgoDB, settings)
		require.NoError(t, err)
		wbc.GitClient = gitMock

		applicationImages := &ApplicationImages{
			Application:     app,
			Images:          ImageList{},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, nil)
		assert.Errorf(t, err, "cannot checkout")
	})

	t.Run("Cannot commit", func(t *testing.T) {
		gitMock, _, cleanup := mockGit(t)
		defer cleanup()
		gitMock.On("Checkout", mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Add", mock.Anything).Return(nil)
		gitMock.On("Commit", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(fmt.Errorf("cannot commit"))
		gitMock.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}
		ctx := context.Background()
		wbc, err := newWBCFromSettings(ctx, &app, &kubeClient, commitTestArgoDB, settings)
		require.NoError(t, err)
		wbc.GitClient = gitMock

		applicationImages := &ApplicationImages{
			Application:     app,
			Images:          ImageList{},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, nil)
		assert.Errorf(t, err, "cannot commit")
	})

	t.Run("Cannot push", func(t *testing.T) {
		gitMock, _, cleanup := mockGit(t)
		defer cleanup()
		gitMock.On("Checkout", mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Add", mock.Anything).Return(nil)
		gitMock.On("Commit", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(fmt.Errorf("cannot push"))
		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}
		ctx := context.Background()
		wbc, err := newWBCFromSettings(ctx, &app, &kubeClient, commitTestArgoDB, settings)
		require.NoError(t, err)
		wbc.GitClient = gitMock

		applicationImages := &ApplicationImages{
			Application:     app,
			Images:          ImageList{},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, nil)
		assert.Errorf(t, err, "cannot push")
	})

	t.Run("Cannot resolve default branch", func(t *testing.T) {
		app := app.DeepCopy()
		gitMock, _, cleanup := mockGit(t)
		defer cleanup()
		gitMock.On("Checkout", mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Add", mock.Anything).Return(nil)
		gitMock.On("Commit", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("Push", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitMock.On("SymRefToBranch", mock.Anything).Return("", fmt.Errorf("failed to resolve ref"))
		// Create iuapi.WriteBackConfig that represents the same configuration as the annotations
		settings := &iuapi.WriteBackConfig{
			Method: new("git"),
			GitConfig: &iuapi.GitConfig{
				Branch: new("mybranch:mytargetbranch"),
			},
		}

		ctx := context.Background()
		wbc, err := newWBCFromSettings(ctx, app, &kubeClient, commitTestArgoDB, settings)
		require.NoError(t, err)
		wbc.GitClient = gitMock
		app.Spec.Source.TargetRevision = "HEAD"
		wbc.GitBranch = ""

		applicationImages := &ApplicationImages{
			Application:     *app,
			Images:          ImageList{},
			WriteBackConfig: wbc,
		}
		_, err = commitChanges(ctx, applicationImages, nil)
		assert.Errorf(t, err, "failed to resolve ref")
	})
}

func Test_parseKustomizeBase(t *testing.T) {
	cases := []struct {
		name     string
		expected string
		target   string
		path     string
	}{
		{"default", ".", "kustomization", ""},
		{"explicit default", ".", "kustomization:.", "."},
		{"default path, explicit target", ".", "kustomization:.", ""},
		{"default target with path", "foo/bar", "kustomization", "foo/bar"},
		{"default both", ".", "kustomization", ""},
		{"absolute path", "foo", "kustomization:/foo", "bar"},
		{"relative path", "bar/foo", "kustomization:foo", "bar"},
		{"sibling path", "bar/baz", "kustomization:../baz", "bar/foo"},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, parseKustomizeBase(tt.target, tt.path))
		})
	}
}

func Test_parseTarget(t *testing.T) {
	cases := []struct {
		name     string
		expected string
		target   string
		path     string
	}{
		{"default", "values.yaml", "helmvalues", ""},
		{"explicit default", "values.yaml", "helmvalues:./values.yaml", "."},
		{"default path, explicit target", "values.yaml", "helmvalues:./values.yaml", ""},
		{"default target with path", "foo/bar/values.yaml", "helmvalues", "foo/bar"},
		{"default both", "values.yaml", "helmvalues", ""},
		{"absolute path", "foo/app-values.yaml", "helmvalues:/foo/app-values.yaml", "bar"},
		{"relative path", "bar/foo/app-values.yaml", "helmvalues:foo/app-values.yaml", "bar"},
		{"sibling path", "bar/baz/app-values.yaml", "helmvalues:../baz/app-values.yaml", "bar/foo"},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, parseTarget(tt.target, tt.path))
		})
	}
}

func mockGit(t *testing.T) (gitMock *gitmock.Client, dir string, cleanup func()) {
	dir, err := os.MkdirTemp("", "wb-kust")
	assert.NoError(t, err)
	gitMock = &gitmock.Client{}
	gitMock.On("Root").Return(dir)
	gitMock.On("Init").Return(nil)
	gitMock.On("ShallowFetch", mock.Anything, mock.Anything).Return(nil)
	return gitMock, dir, func() {
		_ = os.RemoveAll(dir)
	}
}

func Test_GetRepositoryLock(t *testing.T) {
	state := NewSyncIterationState()

	// Test case 1: Get lock for a repository that doesn't exist in the state
	repo1 := "repo1"
	lock1 := state.GetRepositoryLock(repo1)
	require.NotNil(t, lock1)
	require.Equal(t, lock1, state.repositoryLocks[repo1])

	// Test case 2: Get lock for the same repository again, should return the same lock
	lock2 := state.GetRepositoryLock(repo1)
	require.Equal(t, lock1, lock2)

	// Test case 3: Get lock for a different repository, should return a different lock
	repo2 := "repo2"
	lock3 := state.GetRepositoryLock(repo2)
	require.NotNil(t, lock3)
	require.NotNil(t, state.repositoryLocks[repo2])
	require.Equal(t, lock3, state.repositoryLocks[repo2])
}

func Test_mergeKustomizeOverride(t *testing.T) {
	tests := []struct {
		name     string
		existing *v1alpha1.KustomizeImages
		new      *v1alpha1.KustomizeImages
		expected *v1alpha1.KustomizeImages
	}{
		{"with-tag", &v1alpha1.KustomizeImages{"nginx:foo"},
			&v1alpha1.KustomizeImages{"nginx:foo"},
			&v1alpha1.KustomizeImages{"nginx:foo"}},
		{"no-tag", &v1alpha1.KustomizeImages{"nginx:foo"},
			&v1alpha1.KustomizeImages{"nginx"},
			&v1alpha1.KustomizeImages{"nginx:foo"}},
		{"with-tag-1", &v1alpha1.KustomizeImages{"nginx"},
			&v1alpha1.KustomizeImages{"nginx:latest"},
			&v1alpha1.KustomizeImages{"nginx:latest"}},
		{"with-tag-sha", &v1alpha1.KustomizeImages{"nginx:latest"},
			&v1alpha1.KustomizeImages{"nginx:latest@sha256:91734281c0ebfc6f1aea979cffeed5079cfe786228a71cc6f1f46a228cde6e34"},
			&v1alpha1.KustomizeImages{"nginx:latest@sha256:91734281c0ebfc6f1aea979cffeed5079cfe786228a71cc6f1f46a228cde6e34"}},

		{"2-images", &v1alpha1.KustomizeImages{"nginx:latest",
			"bitnami/nginx:latest@sha256:1a2fe3f9f6d1d38d5a7ee35af732fdb7d15266ec3dbc79bbc0355742cd24d3ec"},
			&v1alpha1.KustomizeImages{"nginx:latest@sha256:91734281c0ebfc6f1aea979cffeed5079cfe786228a71cc6f1f46a228cde6e34",
				"bitnami/nginx@sha256:1a2fe3f9f6d1d38d5a7ee35af732fdb7d15266ec3dbc79bbc0355742cd24d3ec"},
			&v1alpha1.KustomizeImages{"nginx:latest@sha256:91734281c0ebfc6f1aea979cffeed5079cfe786228a71cc6f1f46a228cde6e34",
				"bitnami/nginx:latest@sha256:1a2fe3f9f6d1d38d5a7ee35af732fdb7d15266ec3dbc79bbc0355742cd24d3ec"}},

		{"with-registry", &v1alpha1.KustomizeImages{"quay.io/nginx:latest"},
			&v1alpha1.KustomizeImages{"quay.io/nginx:latest"},
			&v1alpha1.KustomizeImages{"quay.io/nginx:latest"}},
		{"with-registry-1", &v1alpha1.KustomizeImages{"quay.io/nginx:latest"},
			&v1alpha1.KustomizeImages{"docker.io/nginx:latest"},
			&v1alpha1.KustomizeImages{"docker.io/nginx:latest", "quay.io/nginx:latest"}},
		{"o_is_nil", &v1alpha1.KustomizeImages{"nginx:foo"},
			nil,
			&v1alpha1.KustomizeImages{"nginx:foo"}},
		{"t_is_nil", nil,
			&v1alpha1.KustomizeImages{"nginx:foo"},
			&v1alpha1.KustomizeImages{"nginx:foo"}},
		{"both_are_nil", nil,
			nil,
			nil},
		{"add_to_empty", &v1alpha1.KustomizeImages{},
			&v1alpha1.KustomizeImages{"nginx:foo"},
			&v1alpha1.KustomizeImages{"nginx:foo"}},
		// Test case for GitHub issue #1411 - docker.io explicit vs implicit should be treated as same image
		{"docker-io-explicit-vs-implicit", &v1alpha1.KustomizeImages{"docker.io/library/nginx:1.0.0"},
			&v1alpha1.KustomizeImages{"nginx:1.0.1"},
			&v1alpha1.KustomizeImages{"nginx:1.0.1"}},
		{"docker-io-explicit-vs-implicit-with-org", &v1alpha1.KustomizeImages{"docker.io/jannfis/foobar:1.0.0"},
			&v1alpha1.KustomizeImages{"jannfis/foobar:1.0.1"},
			&v1alpha1.KustomizeImages{"jannfis/foobar:1.0.1"}},
		// Test case for ECR-style images (issue #1411 user scenario)
		{"ecr-same-format-update", &v1alpha1.KustomizeImages{"123456.abc.ecr.us-east-1.amazonaws.com/myrepo:v1.0.0"},
			&v1alpha1.KustomizeImages{"123456.abc.ecr.us-east-1.amazonaws.com/myrepo:v1.0.1"},
			&v1alpha1.KustomizeImages{"123456.abc.ecr.us-east-1.amazonaws.com/myrepo:v1.0.1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			existingImages := kustomizeOverride{
				Kustomize: kustomizeImages{
					Images: tt.existing,
				},
			}
			newImages := kustomizeOverride{
				Kustomize: kustomizeImages{
					Images: tt.new,
				},
			}
			expectedImages := kustomizeOverride{
				Kustomize: kustomizeImages{
					Images: tt.expected,
				},
			}

			mergeKustomizeOverride(&existingImages, &newImages)
			if expectedImages.Kustomize.Images == nil {
				assert.Nil(t, existingImages.Kustomize.Images)
			} else {
				require.NotNil(t, existingImages.Kustomize.Images)
				assert.ElementsMatch(t, *expectedImages.Kustomize.Images, *existingImages.Kustomize.Images)
			}
		})
	}
}

func Test_sortHelmParameters(t *testing.T) {
	tests := []struct {
		name     string
		input    []v1alpha1.HelmParameter
		expected []v1alpha1.HelmParameter
	}{
		{
			"unsorted",
			[]v1alpha1.HelmParameter{
				{Name: "charlie", Value: "3"},
				{Name: "alpha", Value: "1"},
				{Name: "bravo", Value: "2"},
			}, []v1alpha1.HelmParameter{
				{Name: "alpha", Value: "1"},
				{Name: "bravo", Value: "2"},
				{Name: "charlie", Value: "3"},
			}},
		{
			"already sorted",
			[]v1alpha1.HelmParameter{
				{Name: "a", Value: "1"},
				{Name: "b", Value: "2"},
			}, []v1alpha1.HelmParameter{
				{Name: "a", Value: "1"},
				{Name: "b", Value: "2"},
			}},
		{
			"empty",
			[]v1alpha1.HelmParameter{},
			[]v1alpha1.HelmParameter{}},
		{
			"single element",
			[]v1alpha1.HelmParameter{
				{Name: "only", Value: "1"},
			}, []v1alpha1.HelmParameter{
				{Name: "only", Value: "1"},
			}},
		{
			"preserves all fields",
			[]v1alpha1.HelmParameter{
				{Name: "image.tag", Value: "v2.0.0", ForceString: true},
				{Name: "image.name", Value: "nginx", ForceString: false},
			}, []v1alpha1.HelmParameter{
				{Name: "image.name", Value: "nginx", ForceString: false},
				{Name: "image.tag", Value: "v2.0.0", ForceString: true},
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sortHelmParameters(tt.input)
			assert.Equal(t, tt.expected, tt.input)
		})
	}
}

func Test_MarshalParamsOverride_Plugin(t *testing.T) {
	t.Run("Plugin source from scratch", func(t *testing.T) {
		expected := `
plugin:
  env:
  - name: IMAGE_NAME
    value: myregistry/redis
  - name: IMAGE_TAG
    value: 7.0.0
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "testapp"},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Plugin: &v1alpha1.ApplicationSourcePlugin{
						Name: "helmfile",
						Env: v1alpha1.Env{
							{Name: "IMAGE_NAME", Value: "myregistry/redis"},
							{Name: "IMAGE_TAG", Value: "7.0.0"},
							{Name: "UNRELATED_VAR", Value: "keep-me"},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
			},
		}
		applicationImages := &ApplicationImages{
			Application:     app,
			WriteBackConfig: &WriteBackConfig{Method: WriteBackGit},
			Images: ImageList{
				{
					ContainerImage: image.NewFromIdentifier("redis=myregistry/redis:7.0.0"),
					PluginEnvName:  "IMAGE_NAME",
					PluginEnvTag:   "IMAGE_TAG",
				},
			},
		}

		result, err := marshalParamsOverride(context.Background(), applicationImages, nil)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(result)))
	})

	t.Run("Plugin source merges with existing data", func(t *testing.T) {
		expected := `
plugin:
  env:
  - name: EXISTING_VAR
    value: keep
  - name: IMAGE_TAG
    value: 8.0.0
`
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "testapp"},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Plugin: &v1alpha1.ApplicationSourcePlugin{
						Env: v1alpha1.Env{
							{Name: "IMAGE_TAG", Value: "8.0.0"},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
			},
		}
		originalData := []byte(`
plugin:
  env:
  - name: EXISTING_VAR
    value: keep
  - name: IMAGE_TAG
    value: "7.0.0"
`)
		applicationImages := &ApplicationImages{
			Application:     app,
			WriteBackConfig: &WriteBackConfig{Method: WriteBackGit},
			Images: ImageList{
				{
					ContainerImage: image.NewFromIdentifier("redis=myregistry/redis:8.0.0"),
					PluginEnvSpec:  "IMAGE_TAG",
				},
			},
		}

		result, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(expected), strings.TrimSpace(string(result)))
	})

	t.Run("Plugin source returns empty when plugin is nil", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "testapp"},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
			},
		}
		applicationImages := &ApplicationImages{
			Application:     app,
			WriteBackConfig: &WriteBackConfig{Method: WriteBackGit},
			Images: ImageList{
				{
					ContainerImage: image.NewFromIdentifier("redis=myregistry/redis:7.0.0"),
					PluginEnvName:  "IMAGE_NAME",
					PluginEnvTag:   "IMAGE_TAG",
				},
			},
		}

		result, err := marshalParamsOverride(context.Background(), applicationImages, nil)
		require.NoError(t, err)
		assert.Empty(t, result)
	})

	t.Run("Helm hack preserved - plugin app with helm targets uses Helm marshaling", func(t *testing.T) {
		app := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "testapp"},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					Helm: &v1alpha1.ApplicationSourceHelm{
						Parameters: []v1alpha1.HelmParameter{
							{Name: "image.tag", Value: "7.0.0", ForceString: true},
						},
					},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypePlugin,
			},
		}
		applicationImages := &ApplicationImages{
			Application: app,
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackGit,
				Target: ".argocd-source-testapp.yaml",
			},
			Images: ImageList{
				{
					ContainerImage: image.NewFromIdentifier("redis=myregistry/redis:7.0.0"),
					HelmImageTag:   "image.tag",
				},
			},
		}

		result, err := marshalParamsOverride(context.Background(), applicationImages, nil)
		require.NoError(t, err)
		assert.Contains(t, string(result), "helm:")
		assert.Contains(t, string(result), "parameters:")
		assert.NotContains(t, string(result), "plugin:")
	})
}

// multiImageHelmValuesApp builds a two-image Helm application whose live images
// both carry a registry prefix, while the values file keeps them in short form.
// helmParams is what SetHelmImage left in the Application this cycle.
func multiImageHelmValuesApp(helmParams []v1alpha1.HelmParameter) v1alpha1.Application {
	return v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "testapp"},
		Spec: v1alpha1.ApplicationSpec{
			Source: &v1alpha1.ApplicationSource{
				RepoURL:        "https://example.com/example",
				TargetRevision: "main",
				Helm:           &v1alpha1.ApplicationSourceHelm{Parameters: helmParams},
			},
		},
		Status: v1alpha1.ApplicationStatus{
			SourceType: v1alpha1.ApplicationSourceTypeHelm,
			Summary: v1alpha1.ApplicationSummary{
				Images: []string{
					"registry.example.com/backend:1.1.0a369",
					"registry.example.com/admin:2.1.0a713",
				},
			},
		},
	}
}

// TestMarshalParamsOverride_Issue1873 covers the two write-back defects reported
// in https://github.com/argoproj-labs/argocd-image-updater/issues/1873, where an
// ImageUpdater tracks several images of one application in a shared helmvalues
// file and one of them is configured with forceUpdate.
func TestMarshalParamsOverride_Issue1873(t *testing.T) {
	const shortFormValues = `backend:
  image:
    repository: "backend"
    tag: "1.1.0a369"
frontend:
  admin:
    image:
      repository: "admin"
      tag: "2.1.0a713"
`

	// An image that was skipped before setAppImage ran - a registry error, no
	// tag matching the constraint, a failed signature check - has no Helm
	// parameter this cycle. Its entries in the values file must be left exactly
	// as they are, even though a write-back triggered by another image rewrites
	// the file.
	t.Run("image without a parameter this cycle keeps its values file entries", func(t *testing.T) {
		// Only backend, the forceUpdate image, got parameters this cycle.
		app := multiImageHelmValuesApp([]v1alpha1.HelmParameter{
			{Name: "backend.image.repository", Value: "registry.example.com/backend", ForceString: true},
			{Name: "backend.image.tag", Value: "1.1.0a369", ForceString: true},
		})

		backend := NewImage(image.NewFromIdentifier("backend=registry.example.com/backend"))
		backend.HelmImageName = "backend.image.repository"
		backend.HelmImageTag = "backend.image.tag"
		backend.ForceUpdate = true

		admin := NewImage(image.NewFromIdentifier("admin=registry.example.com/admin"))
		admin.HelmImageName = "frontend.admin.image.repository"
		admin.HelmImageTag = "frontend.admin.image.tag"

		result, err := marshalParamsOverride(context.Background(), &ApplicationImages{
			Application:     app,
			Images:          ImageList{backend, admin},
			WriteBackConfig: &WriteBackConfig{Target: "./values.yaml"},
		}, []byte(shortFormValues))
		require.NoError(t, err)
		assert.Equal(t, shortFormValues, string(result))
	})

	// Same situation with an image-spec target. The fallback used to write the
	// image name without its tag, leaving a tagless reference behind.
	t.Run("image-spec without a parameter this cycle keeps its tag", func(t *testing.T) {
		const specValues = `backend:
  image: "registry.example.com/backend:1.1.0a369"
frontend:
  admin:
    image: "registry.example.com/admin:2.1.0a713"
`
		app := multiImageHelmValuesApp([]v1alpha1.HelmParameter{
			{Name: "backend.image", Value: "registry.example.com/backend:1.1.0a369", ForceString: true},
		})

		backend := NewImage(image.NewFromIdentifier("backend=registry.example.com/backend"))
		backend.HelmImageSpec = "backend.image"

		admin := NewImage(image.NewFromIdentifier("admin=registry.example.com/admin"))
		admin.HelmImageSpec = "frontend.admin.image"

		result, err := marshalParamsOverride(context.Background(), &ApplicationImages{
			Application:     app,
			Images:          ImageList{backend, admin},
			WriteBackConfig: &WriteBackConfig{Target: "./values.yaml"},
		}, []byte(specValues))
		require.NoError(t, err)
		assert.Equal(t, specValues, string(result))
	})

	// A tag already committed to git but not yet rolled out must not be reverted
	// to the tag the cluster is still running.
	t.Run("image without a parameter this cycle does not revert a committed tag", func(t *testing.T) {
		app := multiImageHelmValuesApp(nil)
		// The file is ahead of the cluster, which still runs 2.1.0a713.
		const aheadOfCluster = `frontend:
  admin:
    image:
      repository: "admin"
      tag: "2.2.0a800"
`
		admin := NewImage(image.NewFromIdentifier("admin=registry.example.com/admin"))
		admin.HelmImageName = "frontend.admin.image.repository"
		admin.HelmImageTag = "frontend.admin.image.tag"

		result, err := marshalParamsOverride(context.Background(), &ApplicationImages{
			Application:     app,
			Images:          ImageList{admin},
			WriteBackConfig: &WriteBackConfig{Target: "./values.yaml"},
		}, []byte(aheadOfCluster))
		require.NoError(t, err)
		assert.Equal(t, aheadOfCluster, string(result))
	})

	// The fallback still has to seed keys the values file does not carry yet,
	// which is what it was introduced for.
	t.Run("missing keys are still seeded from the image", func(t *testing.T) {
		app := multiImageHelmValuesApp(nil)

		admin := NewImage(image.NewFromIdentifier("admin=registry.example.com/admin"))
		admin.HelmImageName = "frontend.admin.image.repository"
		admin.HelmImageTag = "frontend.admin.image.tag"

		result, err := marshalParamsOverride(context.Background(), &ApplicationImages{
			Application:     app,
			Images:          ImageList{admin},
			WriteBackConfig: &WriteBackConfig{Target: "./values.yaml"},
		}, []byte("other: value\n"))
		require.NoError(t, err)
		assert.Contains(t, string(result), "repository: registry.example.com/admin")
		assert.Contains(t, string(result), "tag: 2.1.0a713")
	})

	// Omitting manifestTargets.helm.name used to default every image to the
	// same "image.name" path, so the images overwrote each other and left one
	// stray key behind that belonged to whichever image was processed last.
	t.Run("omitting helm.name writes no image name at all", func(t *testing.T) {
		app := multiImageHelmValuesApp([]v1alpha1.HelmParameter{
			{Name: "backend.image.tag", Value: "1.1.0a369", ForceString: true},
			{Name: "frontend.admin.image.tag", Value: "2.1.0a713", ForceString: true},
		})

		backend := NewImage(image.NewFromIdentifier("backend=registry.example.com/backend"))
		backend.HelmImageTag = "backend.image.tag"

		admin := NewImage(image.NewFromIdentifier("admin=registry.example.com/admin"))
		admin.HelmImageTag = "frontend.admin.image.tag"

		const tagOnlyValues = `backend:
  image:
    tag: "1.1.0a369"
frontend:
  admin:
    image:
      tag: "2.1.0a713"
`
		result, err := marshalParamsOverride(context.Background(), &ApplicationImages{
			Application:     app,
			Images:          ImageList{backend, admin},
			WriteBackConfig: &WriteBackConfig{Target: "./values.yaml"},
		}, []byte(tagOnlyValues))
		require.NoError(t, err)
		assert.Equal(t, tagOnlyValues, string(result))
	})

	// The same default also reached the .argocd-source override file, which
	// committed an image.name parameter no image had asked for. A stale one
	// left in the live Application by an older release must not be picked up
	// as managed either.
	t.Run("omitting helm.name writes no image name to the override file", func(t *testing.T) {
		app := multiImageHelmValuesApp([]v1alpha1.HelmParameter{
			{Name: "frontend.admin.image.tag", Value: "2.1.0a713", ForceString: true},
			{Name: "image.name", Value: "registry.example.com/admin", ForceString: true},
		})

		admin := NewImage(image.NewFromIdentifier("admin=registry.example.com/admin"))
		admin.HelmImageTag = "frontend.admin.image.tag"

		result, err := marshalParamsOverride(context.Background(), &ApplicationImages{
			Application:     app,
			Images:          ImageList{admin},
			WriteBackConfig: &WriteBackConfig{Target: ".argocd-source-testapp.yaml"},
		}, nil)
		require.NoError(t, err)
		assert.Contains(t, string(result), "name: frontend.admin.image.tag")
		assert.NotContains(t, string(result), "image.name")
	})
}

// TestMarshalParamsOverride_PartialHelmTargets pins down that an image which
// configures only part of manifestTargets.helm is written back without an
// error. Configuring only one of name and tag used to be rejected with a
// missing-parameter error, and the half that is not configured must now simply
// be left out of the write-back rather than be defaulted into a path shared
// with every other image - see TestMarshalParamsOverride_Issue1873.
func TestMarshalParamsOverride_PartialHelmTargets(t *testing.T) {
	app := func(params []v1alpha1.HelmParameter) v1alpha1.Application {
		return v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "testapp"},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
					Helm:           &v1alpha1.ApplicationSourceHelm{Parameters: params},
				},
			},
			Status: v1alpha1.ApplicationStatus{
				SourceType: v1alpha1.ApplicationSourceTypeHelm,
				Summary: v1alpha1.ApplicationSummary{
					Images: []string{"registry.example.com/admin:2.1.0a713"},
				},
			},
		}
	}

	for _, tt := range []struct {
		name          string
		helmName      string
		helmTag       string
		helmSpec      string
		target        string
		params        []v1alpha1.HelmParameter
		originalData  string
		expectWritten []string
		expectAbsent  []string
	}{
		{
			name:          "tag only into a new values file",
			helmTag:       "frontend.image.tag",
			target:        "./values.yaml",
			expectWritten: []string{"tag: 2.1.0a713"},
			expectAbsent:  []string{"repository:", "name:"},
		},
		{
			name:          "name only into a new values file",
			helmName:      "frontend.image.repository",
			target:        "./values.yaml",
			expectWritten: []string{"repository: registry.example.com/admin"},
			expectAbsent:  []string{"tag:"},
		},
		{
			name:          "spec only into a new values file",
			helmSpec:      "frontend.image",
			target:        "./values.yaml",
			expectWritten: []string{"image: registry.example.com/admin:2.1.0a713"},
		},
		{
			name:          "neither still falls back to the defaults",
			target:        "./values.yaml",
			expectWritten: []string{"name: registry.example.com/admin", "tag: 2.1.0a713"},
		},
		{
			name:          "tag only with the parameter resolved this cycle",
			helmTag:       "frontend.image.tag",
			target:        "./values.yaml",
			params:        []v1alpha1.HelmParameter{{Name: "frontend.image.tag", Value: "2.1.0a713", ForceString: true}},
			originalData:  "frontend:\n  image:\n    tag: \"1.0.0\"\n",
			expectWritten: []string{"tag: \"2.1.0a713\""},
			expectAbsent:  []string{"repository:", "name:"},
		},
		{
			name:          "tag only into the override file",
			helmTag:       "frontend.image.tag",
			target:        ".argocd-source-testapp.yaml",
			params:        []v1alpha1.HelmParameter{{Name: "frontend.image.tag", Value: "2.1.0a713", ForceString: true}},
			expectWritten: []string{"name: frontend.image.tag"},
			expectAbsent:  []string{"image.name"},
		},
		{
			name:          "name only into the override file",
			helmName:      "frontend.image.repository",
			target:        ".argocd-source-testapp.yaml",
			params:        []v1alpha1.HelmParameter{{Name: "frontend.image.repository", Value: "registry.example.com/admin", ForceString: true}},
			expectWritten: []string{"name: frontend.image.repository"},
			expectAbsent:  []string{"image.tag"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			im := NewImage(image.NewFromIdentifier("admin=registry.example.com/admin"))
			im.HelmImageName = tt.helmName
			im.HelmImageTag = tt.helmTag
			im.HelmImageSpec = tt.helmSpec

			result, err := marshalParamsOverride(context.Background(), &ApplicationImages{
				Application:     app(tt.params),
				Images:          ImageList{im},
				WriteBackConfig: &WriteBackConfig{Target: tt.target},
			}, []byte(tt.originalData))
			require.NoError(t, err)
			for _, want := range tt.expectWritten {
				assert.Contains(t, string(result), want)
			}
			for _, notWant := range tt.expectAbsent {
				assert.NotContains(t, string(result), notWant)
			}
		})
	}
}

// TestMarshalParamsOverride_PreservesFormatting verifies that when every write
// updates an existing key, the values file is patched in place with byte-exact
// preservation of comments, blank lines, indentation, anchors and inline
// comment alignment.
func TestMarshalParamsOverride_PreservesFormatting(t *testing.T) {
	originalData := []byte(`# This is a header comment describing the values file
# It spans multiple lines

# Global settings section
global:
  # Environment configuration
  environment: production
  debug: false

# Image configuration with anchors
images:
  # Primary application image
  app: &app-image
    repository: myapp
    tag: v1.0.0  # Current version
    pullPolicy: IfNotPresent

  # Sidecar image using alias
  sidecar:
    <<: *app-image
    tag: v1.0.0

# Database settings
database:
  host: localhost
  port: 5432

  # Connection pool settings
  pool:
    minSize: 5
    maxSize: 20
`)

	// Only tag updates; the repository keys already exist and are unchanged.
	// Every write targets an existing scalar => in-place patch path.
	expected := `# This is a header comment describing the values file
# It spans multiple lines

# Global settings section
global:
  # Environment configuration
  environment: production
  debug: false

# Image configuration with anchors
images:
  # Primary application image
  app: &app-image
    repository: myapp
    tag: v2.0.0  # Current version
    pullPolicy: IfNotPresent

  # Sidecar image using alias
  sidecar:
    <<: *app-image
    tag: v2.0.0

# Database settings
database:
  host: localhost
  port: 5432

  # Connection pool settings
  pool:
    minSize: 5
    maxSize: 20
`

	app := v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "testapp"},
		Spec: v1alpha1.ApplicationSpec{
			Sources: []v1alpha1.ApplicationSource{
				{
					Chart: "my-app",
					Helm: &v1alpha1.ApplicationSourceHelm{
						ReleaseName: "my-app",
						ValueFiles:  []string{"$values/some/dir/values.yaml"},
						Parameters: []v1alpha1.HelmParameter{
							{Name: "images.app.repository", Value: "myapp", ForceString: true},
							{Name: "images.app.tag", Value: "v2.0.0", ForceString: true},
							{Name: "images.sidecar.tag", Value: "v2.0.0", ForceString: true},
						},
					},
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
				},
				{Ref: "values", RepoURL: "https://example.com/example2", TargetRevision: "main"},
			},
		},
		Status: v1alpha1.ApplicationStatus{
			SourceTypes: []v1alpha1.ApplicationSourceType{v1alpha1.ApplicationSourceTypeHelm, ""},
			Summary:     v1alpha1.ApplicationSummary{Images: []string{"myapp:v1.0.0"}},
		},
	}

	imApp := NewImage(image.NewFromIdentifier("app=myapp"))
	imApp.HelmImageName = "images.app.repository"
	imApp.HelmImageTag = "images.app.tag"
	// sidecar: track only the tag, whose key exists; reuse an existing name key
	// so no key needs creating.
	imSidecar := NewImage(image.NewFromIdentifier("sidecar=myapp"))
	imSidecar.HelmImageName = "images.app.repository"
	imSidecar.HelmImageTag = "images.sidecar.tag"

	applicationImages := &ApplicationImages{
		Application:     app,
		Images:          ImageList{imApp, imSidecar},
		WriteBackConfig: &WriteBackConfig{Target: "./test-values.yaml"},
	}

	out, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
	require.NoError(t, err)
	assert.Equal(t, expected, string(out), "in-place patch should preserve formatting byte-for-byte")
}

// TestMarshalParamsOverride_PreservesBlockScalars verifies that updating a tag
// does not corrupt an unrelated multiline block scalar (with its own blank
// lines) elsewhere in the file.
func TestMarshalParamsOverride_PreservesBlockScalars(t *testing.T) {
	originalData := []byte(`config:
  # a multiline message with an internal blank line
  motd: |
    Welcome to the app.

    Please log in.
  image:
    repository: myapp
    tag: v1.0.0
`)

	expected := `config:
  # a multiline message with an internal blank line
  motd: |
    Welcome to the app.

    Please log in.
  image:
    repository: myapp
    tag: v2.0.0
`

	app := v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "testapp"},
		Spec: v1alpha1.ApplicationSpec{
			Sources: []v1alpha1.ApplicationSource{
				{
					Chart: "my-app",
					Helm: &v1alpha1.ApplicationSourceHelm{
						ReleaseName: "my-app",
						ValueFiles:  []string{"$values/some/dir/values.yaml"},
						Parameters: []v1alpha1.HelmParameter{
							{Name: "config.image.repository", Value: "myapp", ForceString: true},
							{Name: "config.image.tag", Value: "v2.0.0", ForceString: true},
						},
					},
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
				},
				{Ref: "values", RepoURL: "https://example.com/example2", TargetRevision: "main"},
			},
		},
		Status: v1alpha1.ApplicationStatus{
			SourceTypes: []v1alpha1.ApplicationSourceType{v1alpha1.ApplicationSourceTypeHelm, ""},
			Summary:     v1alpha1.ApplicationSummary{Images: []string{"myapp:v1.0.0"}},
		},
	}

	im := NewImage(image.NewFromIdentifier("app=myapp"))
	im.HelmImageName = "config.image.repository"
	im.HelmImageTag = "config.image.tag"

	applicationImages := &ApplicationImages{
		Application:     app,
		Images:          ImageList{im},
		WriteBackConfig: &WriteBackConfig{Target: "./test-values.yaml"},
	}

	out, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
	require.NoError(t, err)
	assert.Equal(t, expected, string(out), "block scalar and its internal blank line must be preserved")
}

// TestIsSafePlainScalar covers the values that may be patched in place as
// unquoted plain scalars versus those that must fall back to re-marshalling
// (so they get quoted). In particular, strings a YAML parser would resolve as
// a number, bool or null must be rejected.
func TestIsSafePlainScalar(t *testing.T) {
	safe := []string{"v1.0.0", "myapp", "1.2.3", "sha256-abc", "release-2024"}
	for _, s := range safe {
		assert.True(t, isSafePlainScalar(s), "%q should be safe to write unquoted", s)
	}

	unsafe := []string{
		"",                   // empty
		"1.20", "16", "0755", // numbers (would round-trip as int/float)
		"true", "false", // 1.2 booleans
		"yes", "no", "on", "off", "y", "n", // 1.1 booleans
		"null", "~", // null
		"a: b",                                  // mapping-like
		"tag #1",                                // trailing-comment-like
		"-latest", "*anchor", "&anchor", "@ref", // reserved leading chars
	}
	for _, s := range unsafe {
		assert.False(t, isSafePlainScalar(s), "%q should fall back to re-marshalling", s)
	}
}

// TestResolveHelmScalarNode_ArrayIndexMismatch verifies that requesting an
// array index against a node that is not a sequence fails to resolve (rather
// than silently ignoring the index and patching an unrelated node), matching
// setHelmValue's stricter behavior.
func TestResolveHelmScalarNode_ArrayIndexMismatch(t *testing.T) {
	var root yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte("foo:\n  tag: v1.0.0\n"), &root))

	// foo is a mapping, not a sequence, so "foo[2].tag" must not resolve.
	_, err := resolveHelmScalarNode(&root, "foo[2].tag")
	assert.Error(t, err, "index against a non-sequence node should not resolve")

	// sanity check: the plain nested path still resolves.
	node, err := resolveHelmScalarNode(&root, "foo.tag")
	require.NoError(t, err)
	assert.Equal(t, "v1.0.0", node.Value)
}

// TestMarshalParamsOverride_FallsBackForQuotedTarget verifies that when the
// value being updated is itself a quoted scalar (which the in-place patcher
// cannot rewrite safely), marshalParamsOverride falls back to re-marshalling
// and still updates the value to the new tag.
func TestMarshalParamsOverride_FallsBackForQuotedTarget(t *testing.T) {
	originalData := []byte(`config:
  image:
    repository: myapp
    tag: "v1.0.0"
`)

	app := v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "testapp"},
		Spec: v1alpha1.ApplicationSpec{
			Sources: []v1alpha1.ApplicationSource{
				{
					Chart: "my-app",
					Helm: &v1alpha1.ApplicationSourceHelm{
						ReleaseName: "my-app",
						ValueFiles:  []string{"$values/some/dir/values.yaml"},
						Parameters: []v1alpha1.HelmParameter{
							{Name: "config.image.repository", Value: "myapp", ForceString: true},
							{Name: "config.image.tag", Value: "v2.0.0", ForceString: true},
						},
					},
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
				},
				{Ref: "values", RepoURL: "https://example.com/example2", TargetRevision: "main"},
			},
		},
		Status: v1alpha1.ApplicationStatus{
			SourceTypes: []v1alpha1.ApplicationSourceType{v1alpha1.ApplicationSourceTypeHelm, ""},
			Summary:     v1alpha1.ApplicationSummary{Images: []string{"myapp:v1.0.0"}},
		},
	}

	im := NewImage(image.NewFromIdentifier("app=myapp"))
	im.HelmImageName = "config.image.repository"
	im.HelmImageTag = "config.image.tag"

	applicationImages := &ApplicationImages{
		Application:     app,
		Images:          ImageList{im},
		WriteBackConfig: &WriteBackConfig{Target: "./test-values.yaml"},
	}

	out, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
	require.NoError(t, err)

	// The fallback re-marshals the document, so assert on the parsed value
	// rather than on exact bytes.
	var got yaml.Node
	require.NoError(t, yaml.Unmarshal(out, &got))
	tag, err := getHelmValue(&got, "config.image.tag")
	require.NoError(t, err)
	assert.Equal(t, "v2.0.0", tag)
}

// TestMarshalParamsOverride_PreservesDocumentStart_Kustomize verifies that a
// Kustomize write-back keeps a leading YAML document-start marker ("---")
// when the original file had one, and does not introduce one when it didn't.
// argocd-image-updater's write-back re-marshals the target file through a
// yaml.Encoder that has no memory of the source's original formatting, so
// this is a deliberate, explicit round-trip rather than an accident of the
// underlying library - and it has to hold in both directions: always adding
// the marker would just move the "document-start" lint failure onto anyone
// who enforces its absence instead of its presence.
func TestMarshalParamsOverride_PreservesDocumentStart_Kustomize(t *testing.T) {
	app := v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "testapp"},
		Spec: v1alpha1.ApplicationSpec{
			Source: &v1alpha1.ApplicationSource{
				RepoURL:        "https://example.com/example",
				TargetRevision: "main",
				Kustomize: &v1alpha1.ApplicationSourceKustomize{
					Images: v1alpha1.KustomizeImages{"foo"},
				},
			},
		},
		Status: v1alpha1.ApplicationStatus{
			SourceType: v1alpha1.ApplicationSourceTypeKustomize,
		},
	}
	applicationImages := &ApplicationImages{
		Application: app,
		Images:      ImageList{NewImage(image.NewFromIdentifier("nginx"))},
	}

	t.Run("preserves marker when present", func(t *testing.T) {
		originalData := []byte("---\nkustomize:\n  images:\n  - baz\n")
		out, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(string(out), "---\n"),
			"expected output to start with '---', got: %q", string(out))
	})

	t.Run("does not add marker when absent", func(t *testing.T) {
		originalData := []byte("kustomize:\n  images:\n  - baz\n")
		out, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.False(t, strings.HasPrefix(string(out), "---"),
			"expected no '---' in output, got: %q", string(out))
	})

	t.Run("recognizes a tab-separated marker", func(t *testing.T) {
		originalData := []byte("---\t# header\nkustomize:\n  images:\n  - baz\n")
		out, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(string(out), "---\t# header\n"),
			"expected output to start with '---\\t# header\\n', got: %q", string(out))
	})

	t.Run("recognizes a marker after a leading YAML directive", func(t *testing.T) {
		originalData := []byte("%YAML 1.2\n---\nkustomize:\n  images:\n  - baz\n")
		out, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(string(out), "%YAML 1.2\n---\n"),
			"expected output to start with '%%YAML 1.2\\n---\\n', got: %q", string(out))
	})

	t.Run("does not treat an indented marker as a document start", func(t *testing.T) {
		originalData := []byte("   ---\nkustomize:\n  images:\n  - baz\n")
		out, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
		require.NoError(t, err)
		assert.False(t, strings.HasPrefix(string(out), "---"),
			"expected no '---' in output, got: %q", string(out))
	})
}

// TestMarshalParamsOverride_PreservesDocumentStart_HelmFallback exercises the
// applyHelmValueWrites fallback path (setHelmValue + marshalWithIndent, not
// the in-place byte patcher) to confirm it also carries the document-start
// choice through, not just the Kustomize/plugin/plain-Helm branches in
// marshalParamsOverride itself.
func TestMarshalParamsOverride_PreservesDocumentStart_HelmFallback(t *testing.T) {
	originalData := []byte(`---
config:
  image:
    repository: myapp
    tag: "v1.0.0"
`)

	app := v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{Name: "testapp"},
		Spec: v1alpha1.ApplicationSpec{
			Sources: []v1alpha1.ApplicationSource{
				{
					Chart: "my-app",
					Helm: &v1alpha1.ApplicationSourceHelm{
						ReleaseName: "my-app",
						ValueFiles:  []string{"$values/some/dir/values.yaml"},
						Parameters: []v1alpha1.HelmParameter{
							{Name: "config.image.repository", Value: "myapp", ForceString: true},
							{Name: "config.image.tag", Value: "v2.0.0", ForceString: true},
						},
					},
					RepoURL:        "https://example.com/example",
					TargetRevision: "main",
				},
				{Ref: "values", RepoURL: "https://example.com/example2", TargetRevision: "main"},
			},
		},
		Status: v1alpha1.ApplicationStatus{
			SourceTypes: []v1alpha1.ApplicationSourceType{v1alpha1.ApplicationSourceTypeHelm, ""},
			Summary:     v1alpha1.ApplicationSummary{Images: []string{"myapp:v1.0.0"}},
		},
	}

	im := NewImage(image.NewFromIdentifier("app=myapp"))
	im.HelmImageName = "config.image.repository"
	im.HelmImageTag = "config.image.tag"

	applicationImages := &ApplicationImages{
		Application:     app,
		Images:          ImageList{im},
		WriteBackConfig: &WriteBackConfig{Target: "./test-values.yaml"},
	}

	out, err := marshalParamsOverride(context.Background(), applicationImages, originalData)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(out), "---\n"),
		"expected fallback path to preserve leading '---', got: %q", string(out))
}

// TestApplyHelmValueWrites_ArrayIndexMismatchDoesNotPatch exercises the write
// path (not just the resolver): an indexed path against a non-sequence node
// must neither be patched in place nor set via the fallback, so the write
// errors instead of silently rewriting an unrelated scalar.
func TestApplyHelmValueWrites_ArrayIndexMismatchDoesNotPatch(t *testing.T) {
	originalData := []byte("foo:\n  tag: v1.0.0\n")
	var root yaml.Node
	require.NoError(t, yaml.Unmarshal(originalData, &root))

	writes := []helmValueWrite{{kind: "version", path: "foo[2].tag", value: "v2.0.0"}}

	// the in-place patch path must decline (not patch the unrelated foo.tag)...
	_, ok := patchHelmValuesInPlace(&root, originalData, writes)
	assert.False(t, ok, "indexed path against a non-sequence must not patch in place")

	// ...and the full write path must surface an error rather than mis-write.
	_, err := applyHelmValueWrites(&root, originalData, writes)
	assert.Error(t, err, "indexed path against a non-sequence must error")

	// the unrelated value must be untouched.
	tag, err := getHelmValue(&root, "foo.tag")
	require.NoError(t, err)
	assert.Equal(t, "v1.0.0", tag)
}

func Test_CheckApplicationImages(t *testing.T) {
	t.Run("Returns PendingWrite for git write-back when update needed", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.2", "1.0.3"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		imageList := ImageList{
			NewImage(image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1")),
		}

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						RepoURL: "https://github.com/example/repo.git",
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{
								"jannfis/foobar:1.0.1",
							},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{"gcr.io/jannfis/foobar:1.0.1"},
					},
				},
			},
			WriteBackConfig: &WriteBackConfig{
				Method:  WriteBackGit,
				GitRepo: "https://github.com/example/repo.git",
			},
			Images: imageList,
		}

		res, pw := CheckApplicationImages(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())

		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 1, res.NumImagesUpdated)
		assert.NotNil(t, pw, "PendingWrite should be returned for git write-back")
		assert.Equal(t, 1, len(pw.ChangeList))
		assert.Equal(t, "1.0.3", pw.ChangeList[0].NewTag.TagName)
	})

	t.Run("Returns nil PendingWrite when no update needed", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		imageList := ImageList{
			NewImage(image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1")),
		}

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{"jannfis/foobar:1.0.1"},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{"gcr.io/jannfis/foobar:1.0.1"},
					},
				},
			},
			WriteBackConfig: &WriteBackConfig{
				Method:  WriteBackGit,
				GitRepo: "https://github.com/example/repo.git",
			},
			Images: imageList,
		}

		res, pw := CheckApplicationImages(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())

		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 0, res.NumImagesUpdated)
		assert.Nil(t, pw, "PendingWrite should be nil when no update needed")
	})

	t.Run("Commits immediately for argocd write-back method", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.2"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		// The baseline passed to UpdateSpec must be the spec as read, before the
		// new image was set on it. Without it the whole live spec is replaced and
		// concurrent changes made by other clients are reverted.
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything, mock.MatchedBy(func(original *v1alpha1.ApplicationSpec) bool {
			return original != nil &&
				reflect.DeepEqual(original.Source.Kustomize.Images, v1alpha1.KustomizeImages{"jannfis/foobar:1.0.1"})
		})).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		imageList := ImageList{
			NewImage(image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1")),
		}

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{"jannfis/foobar:1.0.1"},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{"gcr.io/jannfis/foobar:1.0.1"},
					},
				},
			},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackApplication,
			},
			Images: imageList,
		}

		res, pw := CheckApplicationImages(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())

		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 1, res.NumImagesUpdated)
		assert.Nil(t, pw, "PendingWrite should be nil for argocd write-back (committed immediately)")
		argoClient.AssertExpectations(t)
	})

	t.Run("Returns nil PendingWrite in dry-run mode", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.2"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		imageList := ImageList{
			NewImage(image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1")),
		}

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{"jannfis/foobar:1.0.1"},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{"gcr.io/jannfis/foobar:1.0.1"},
					},
				},
			},
			WriteBackConfig: &WriteBackConfig{
				Method:  WriteBackGit,
				GitRepo: "https://github.com/example/repo.git",
			},
			Images: imageList,
		}

		res, pw := CheckApplicationImages(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     true,
		}, NewSyncIterationState())

		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 1, res.NumImagesUpdated)
		assert.Nil(t, pw, "PendingWrite should be nil in dry-run mode")
	})

	t.Run("Commits immediately for git write-branch mode (not batchable)", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regClient := regmock.RegistryClient{}
			regClient.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regClient.On("Tags", mock.Anything).Return([]string{"1.0.1", "1.0.2"}, nil)
			regClient.On("ManifestForTag", mock.Anything, mock.Anything).Return(&schema2.DeserializedManifest{}, nil)
			return &regClient, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		imageList := ImageList{
			NewImage(image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1")),
		}

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						RepoURL:        "https://github.com/example/repo.git",
						TargetRevision: "main",
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{"jannfis/foobar:1.0.1"},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{"gcr.io/jannfis/foobar:1.0.1"},
					},
				},
			},
			WriteBackConfig: &WriteBackConfig{
				Method:         WriteBackGit,
				GitRepo:        "https://github.com/example/repo.git",
				GitWriteBranch: "image-updates-{{.SHA256}}",
				GetCreds: func(app *v1alpha1.Application) (git.Creds, error) {
					return git.NopCreds{}, nil
				},
			},
			Images: imageList,
		}

		res, pw := CheckApplicationImages(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())

		assert.Nil(t, pw, "PendingWrite should be nil for write-branch mode (commits immediately)")
		// The immediate commit fails (no real git repo), which resets NumImagesUpdated to 0
		// and increments NumErrors. The key assertion is pw == nil (correct routing).
		assert.Equal(t, 0, res.NumImagesUpdated)
		assert.Equal(t, 1, res.NumErrors)
	})

	t.Run("Image whose manifest target does not match the application type is reported", func(t *testing.T) {
		// Parity with the same UpdateApplication test (upstream #1814): a plugin
		// target on a Helm app makes getAppImage fail, which must count as an error.
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.2", "1.0.3"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		img := NewImage(image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1"))
		img.PluginEnvName = "IMAGE_NAME"
		img.PluginEnvTag = "IMAGE_TAG"

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{Name: "guestbook", Namespace: "guestbook"},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Helm: &v1alpha1.ApplicationSourceHelm{},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeHelm,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{"gcr.io/jannfis/foobar:1.0.1"},
					},
				},
			},
			WriteBackConfig: &WriteBackConfig{
				Method:  WriteBackGit,
				GitRepo: "https://github.com/example/repo.git",
				GetCreds: func(app *v1alpha1.Application) (git.Creds, error) {
					return git.NopCreds{}, nil
				},
			},
			Images: ImageList{img},
		}
		res, pw := CheckApplicationImages(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())
		assert.Nil(t, pw)
		assert.Equal(t, 1, res.NumImagesConsidered)
		assert.Equal(t, 0, res.NumImagesUpdated)
		assert.Equal(t, 1, res.NumErrors)
	})

	t.Run("Commits immediately for GitHub API commit method (not batchable)", func(t *testing.T) {
		// The batch path only pushes with the git CLI, so an app configured for
		// API commits must take the per-app path, and must carry the method on wbc.
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regClient := regmock.RegistryClient{}
			regClient.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regClient.On("Tags", mock.Anything).Return([]string{"1.0.1", "1.0.2"}, nil)
			regClient.On("ManifestForTag", mock.Anything, mock.Anything).Return(&schema2.DeserializedManifest{}, nil)
			return &regClient, nil
		}

		argoClient := argomock.ArgoCD{}
		argoClient.On("UpdateSpec", mock.Anything, mock.Anything).Return(nil, nil)

		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{Name: "guestbook", Namespace: "guestbook"},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						RepoURL:        "https://github.com/example/repo.git",
						TargetRevision: "main",
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{"jannfis/foobar:1.0.1"},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{"gcr.io/jannfis/foobar:1.0.1"},
					},
				},
			},
			WriteBackConfig: &WriteBackConfig{
				Method:  WriteBackGit,
				GitRepo: "https://github.com/example/repo.git",
				GetCreds: func(app *v1alpha1.Application) (git.Creds, error) {
					return git.NopCreds{}, nil
				},
			},
			Images: ImageList{NewImage(image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1"))},
		}

		res, pw := CheckApplicationImages(context.Background(), &UpdateConfiguration{
			NewRegFN:        mockClientFn,
			ArgoClient:      &argoClient,
			KubeClient:      &kubeClient,
			UpdateApp:       appImages,
			GitCommitMethod: GitCommitMethodAPI,
			DryRun:          false,
		}, NewSyncIterationState())

		assert.Nil(t, pw, "PendingWrite should be nil for API commit method (commits immediately)")
		assert.Equal(t, GitCommitMethodAPI, appImages.WriteBackConfig.GitCommitMethod)
		// The immediate commit fails (no real git repo), same as the write-branch test.
		assert.Equal(t, 0, res.NumImagesUpdated)
		assert.Equal(t, 1, res.NumErrors)
	})

	// Regression tests for parity with UpdateApplication: CheckApplicationImages
	// is a fork of the same per-image loop and must apply the same safety checks
	// before returning a PendingWrite, or the batch-commit path can write updates
	// that the non-batched path would have rejected (see cosign-key verification
	// and cross-namespace pullsecret tests on UpdateApplication above).

	t.Run("Test cross-namespace pullsecret reference is rejected", func(t *testing.T) {
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1"}, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeClientsetWithResources(),
			},
		}

		img := NewImage(image.NewFromIdentifier("dummy=jannfis/foobar:1.0.1"))
		img.PullSecret = "pullsecret:other-ns/docker-pull-secret"

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{"jannfis/foobar:1.0.0"},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{"jannfis/foobar:1.0.0"},
					},
				},
			},
			Images: ImageList{img},
			WriteBackConfig: &WriteBackConfig{
				Method: WriteBackGit,
			},
		}

		res, pw := CheckApplicationImages(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())

		assert.Equal(t, 1, res.NumErrors)
		assert.Equal(t, 0, res.NumImagesUpdated)
		assert.Nil(t, pw, "PendingWrite must not be returned when the pull secret namespace check rejects the image")
	})

	t.Run("cosign-key verification fetch failure counts as error", func(t *testing.T) {
		// Before the fix, CheckApplicationImages never called VerifyWithPublicKey,
		// so this mock's ManifestForTag failure would never even be exercised and
		// the (unverified) update would silently succeed.
		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1", "1.0.2"}, nil)
			regMock.On("ManifestForTag", mock.Anything, mock.Anything).Return(nil, fmt.Errorf("registry unavailable"))
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		iuImg := NewImage(image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1"))
		iuImg.EnableVerification = true
		iuImg.Verify = &image.Verify{CosignKey: "not-a-real-key-but-configured"}

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{"jannfis/foobar:1.0.1"},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{"gcr.io/jannfis/foobar:1.0.1"},
					},
				},
			},
			Images: ImageList{iuImg},
			WriteBackConfig: &WriteBackConfig{
				Method:  WriteBackGit,
				GitRepo: "https://github.com/example/repo.git",
			},
		}

		res, pw := CheckApplicationImages(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())

		assert.Equal(t, 1, res.NumErrors)
		assert.Equal(t, 0, res.NumImagesUpdated)
		assert.Nil(t, pw, "PendingWrite must not be returned when signature verification fails")
	})

	t.Run("cosign-key verification succeeds and returns PendingWrite", func(t *testing.T) {
		// Generate a real ECDSA key pair for this test.
		priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
		require.NoError(t, err)
		pemPub := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))

		// Build a DSSE bundle JSON signed with priv, matching what cosign 2.x produces.
		payloadType := "application/vnd.dev.cosign.simplesigning.v1+json"
		imgManifestDigest := godigest.FromBytes(nil).String()
		payload := fmt.Appendf(nil,
			`{"critical":{"image":{"docker-manifest-digest":"%s"}}}`,
			imgManifestDigest,
		)
		pae := append(
			fmt.Appendf(nil, "DSSEv1 %d %s %d ", len(payloadType), payloadType, len(payload)),
			payload...,
		)
		paeHash := sha256.Sum256(pae)
		rawSig, err := ecdsa.SignASN1(rand.Reader, priv, paeHash[:])
		require.NoError(t, err)

		blobJSON := fmt.Sprintf(
			`{"dsseEnvelope":{"payload":"%s","payloadType":"%s","signatures":[{"sig":"%s"}]}}`,
			base64.StdEncoding.EncodeToString(payload),
			payloadType,
			base64.StdEncoding.EncodeToString(rawSig),
		)
		blobBytes := []byte(blobJSON)
		blobDgst := godigest.FromBytes(blobBytes)

		sigManifest := &ocischema.DeserializedManifest{
			Manifest: ocischema.Manifest{
				Layers: []distribution.Descriptor{
					{
						MediaType: "application/vnd.dev.sigstore.bundle.v0.3+json",
						Digest:    blobDgst,
						Size:      int64(len(blobBytes)),
					},
				},
			},
		}
		sigArtifactDgst := godigest.FromBytes([]byte("sig-manifest"))

		mockClientFn := func(endpoint *registry.RegistryEndpoint, username, password string) (registry.RegistryClient, error) {
			regMock := regmock.RegistryClient{}
			regMock.On("NewRepository", mock.Anything, mock.Anything).Return(nil)
			regMock.On("Tags", mock.Anything).Return([]string{"1.0.1", "1.0.2"}, nil)
			regMock.On("ManifestForTag", mock.Anything, mock.Anything).Return(&schema2.DeserializedManifest{}, nil)
			regMock.On("Referrers", mock.Anything, mock.Anything).Return([]distribution.Descriptor{
				{
					MediaType:    "application/vnd.oci.image.manifest.v1+json",
					ArtifactType: "application/vnd.dev.sigstore.bundle.v0.3+json",
					Digest:       sigArtifactDgst,
				},
			}, nil)
			regMock.On("ManifestForDigest", mock.Anything, mock.Anything).Return(sigManifest, nil)
			regMock.On("BlobContent", mock.Anything, mock.Anything).Return(blobBytes, nil)
			return &regMock, nil
		}

		argoClient := argomock.ArgoCD{}
		kubeClient := kube.ImageUpdaterKubernetesClient{
			KubeClient: &registryKube.KubernetesClient{
				Clientset: fake.NewFakeKubeClient(),
			},
		}

		iuImg := NewImage(image.NewFromIdentifier("foobar=gcr.io/jannfis/foobar:>=1.0.1"))
		iuImg.EnableVerification = true
		iuImg.Verify = &image.Verify{CosignKey: pemPub}

		appImages := &ApplicationImages{
			Application: v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "guestbook",
					Namespace: "guestbook",
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						RepoURL: "https://github.com/example/repo.git",
						Kustomize: &v1alpha1.ApplicationSourceKustomize{
							Images: v1alpha1.KustomizeImages{"jannfis/foobar:1.0.1"},
						},
					},
				},
				Status: v1alpha1.ApplicationStatus{
					SourceType: v1alpha1.ApplicationSourceTypeKustomize,
					Summary: v1alpha1.ApplicationSummary{
						Images: []string{"gcr.io/jannfis/foobar:1.0.1"},
					},
				},
			},
			Images: ImageList{iuImg},
			WriteBackConfig: &WriteBackConfig{
				Method:  WriteBackGit,
				GitRepo: "https://github.com/example/repo.git",
			},
		}

		res, pw := CheckApplicationImages(context.Background(), &UpdateConfiguration{
			NewRegFN:   mockClientFn,
			ArgoClient: &argoClient,
			KubeClient: &kubeClient,
			UpdateApp:  appImages,
			DryRun:     false,
		}, NewSyncIterationState())

		assert.Equal(t, 0, res.NumErrors)
		assert.Equal(t, 1, res.NumImagesUpdated)
		assert.NotNil(t, pw, "PendingWrite should be returned once signature verification succeeds")
	})
}

func Test_BatchCommitChangesGit(t *testing.T) {
	t.Run("Empty pending writes returns empty errors", func(t *testing.T) {
		state := NewSyncIterationState()
		errs := BatchCommitChangesGit(context.Background(), []*PendingWrite{}, state)
		assert.Empty(t, errs)
	})

	t.Run("Creds error fails all apps in batch", func(t *testing.T) {
		state := NewSyncIterationState()
		wbc := &WriteBackConfig{
			GitRepo:   "https://github.com/example/repo.git",
			GitBranch: "main",
			Method:    WriteBackGit,
			GetCreds: func(app *v1alpha1.Application) (git.Creds, error) {
				return nil, fmt.Errorf("creds unavailable")
			},
		}
		app1 := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "app1"},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://github.com/example/repo.git",
					TargetRevision: "main",
				},
			},
		}
		app2 := app1.DeepCopy()
		app2.Name = "app2"

		pendingWrites := []*PendingWrite{
			{
				AppName:        "app1",
				ResolvedBranch: "main",
				App: &ApplicationImages{
					Application:     app1,
					WriteBackConfig: wbc,
				},
			},
			{
				AppName:        "app2",
				ResolvedBranch: "main",
				App: &ApplicationImages{
					Application:     *app2,
					WriteBackConfig: wbc,
				},
			},
		}

		errs := BatchCommitChangesGit(context.Background(), pendingWrites, state)
		assert.Len(t, errs, 2)
		assert.Contains(t, errs["app1"].Error(), "creds unavailable")
		assert.Contains(t, errs["app2"].Error(), "creds unavailable")
	})

	t.Run("Acquires repo lock and releases on error", func(t *testing.T) {
		state := NewSyncIterationState()
		wbc := &WriteBackConfig{
			GitRepo:   "/nonexistent/repo.git",
			GitBranch: "main",
			Method:    WriteBackGit,
			GetCreds: func(app *v1alpha1.Application) (git.Creds, error) {
				return git.NopCreds{}, nil
			},
		}
		app1 := v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{Name: "app1"},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "/nonexistent/repo.git",
					TargetRevision: "main",
				},
			},
		}

		pendingWrites := []*PendingWrite{
			{
				AppName:        "app1",
				ResolvedBranch: "main",
				App: &ApplicationImages{
					Application:     app1,
					WriteBackConfig: wbc,
				},
			},
		}

		errs := BatchCommitChangesGit(context.Background(), pendingWrites, state)
		// Should fail (no valid git repo) but not panic or deadlock
		assert.NotEmpty(t, errs)
		assert.Contains(t, errs, "app1")

		// Verify the lock is not held (we can acquire it)
		lock := state.GetRepositoryLock("/nonexistent/repo.git")
		assert.NotNil(t, lock)
		locked := lock.TryLock()
		assert.True(t, locked, "Lock should be released after BatchCommitChangesGit returns")
		if locked {
			lock.Unlock()
		}
	})
}

func Test_PendingWrite_BatchKey(t *testing.T) {
	t.Run("Groups by repo and branch", func(t *testing.T) {
		pw1 := &PendingWrite{
			ResolvedBranch: "main",
			App: &ApplicationImages{
				WriteBackConfig: &WriteBackConfig{
					GitRepo:    "https://github.com/example/repo.git",
					GitBranch:  "main",
					GitCredsID: "repocreds",
				},
			},
		}
		pw2 := &PendingWrite{
			ResolvedBranch: "main",
			App: &ApplicationImages{
				WriteBackConfig: &WriteBackConfig{
					GitRepo:    "https://github.com/example/repo.git",
					GitBranch:  "main",
					GitCredsID: "repocreds",
				},
			},
		}
		pw3 := &PendingWrite{
			ResolvedBranch: "staging",
			App: &ApplicationImages{
				WriteBackConfig: &WriteBackConfig{
					GitRepo:    "https://github.com/example/repo.git",
					GitBranch:  "staging",
					GitCredsID: "repocreds",
				},
			},
		}
		pw4 := &PendingWrite{
			ResolvedBranch: "main",
			App: &ApplicationImages{
				WriteBackConfig: &WriteBackConfig{
					GitRepo:    "https://github.com/other/repo.git",
					GitBranch:  "main",
					GitCredsID: "repocreds",
				},
			},
		}

		assert.Equal(t, pw1.BatchKey(), pw2.BatchKey(), "Same repo+branch+creds should have same key")
		assert.NotEqual(t, pw1.BatchKey(), pw3.BatchKey(), "Different branches should have different keys")
		assert.NotEqual(t, pw1.BatchKey(), pw4.BatchKey(), "Different repos should have different keys")
	})

	t.Run("Uses default branch placeholder when empty", func(t *testing.T) {
		pw := &PendingWrite{
			ResolvedBranch: "",
			App: &ApplicationImages{
				WriteBackConfig: &WriteBackConfig{
					GitRepo:    "https://github.com/example/repo.git",
					GitBranch:  "",
					GitCredsID: "repocreds",
				},
			},
		}
		assert.Contains(t, pw.BatchKey(), "_default_")
	})

	t.Run("Groups by resolved branch not annotation branch", func(t *testing.T) {
		// Two apps pointing at same repo, no annotation branch, but different targetRevisions
		pwMaster := &PendingWrite{
			ResolvedBranch: "master",
			App: &ApplicationImages{
				WriteBackConfig: &WriteBackConfig{
					GitRepo:    "https://github.com/example/repo.git",
					GitCredsID: "repocreds",
				},
			},
		}
		pwFeature := &PendingWrite{
			ResolvedBranch: "feature/my-branch",
			App: &ApplicationImages{
				WriteBackConfig: &WriteBackConfig{
					GitRepo:    "https://github.com/example/repo.git",
					GitCredsID: "repocreds",
				},
			},
		}
		assert.NotEqual(t, pwMaster.BatchKey(), pwFeature.BatchKey(),
			"Apps with different resolved branches must NOT be batched together")
		assert.Contains(t, pwMaster.BatchKey(), "master")
		assert.Contains(t, pwFeature.BatchKey(), "feature/my-branch")
	})

	t.Run("Separates by credential source", func(t *testing.T) {
		pwRepocreds := &PendingWrite{
			ResolvedBranch: "main",
			App: &ApplicationImages{
				WriteBackConfig: &WriteBackConfig{
					GitRepo:    "https://github.com/example/repo.git",
					GitCredsID: "repocreds",
				},
			},
		}
		pwSecret := &PendingWrite{
			ResolvedBranch: "main",
			App: &ApplicationImages{
				WriteBackConfig: &WriteBackConfig{
					GitRepo:    "https://github.com/example/repo.git",
					GitCredsID: "secret:myns/my-git-secret",
				},
			},
		}
		pwSecretSame := &PendingWrite{
			ResolvedBranch: "main",
			App: &ApplicationImages{
				WriteBackConfig: &WriteBackConfig{
					GitRepo:    "https://github.com/example/repo.git",
					GitCredsID: "secret:myns/my-git-secret",
				},
			},
		}
		assert.NotEqual(t, pwRepocreds.BatchKey(), pwSecret.BatchKey(),
			"Apps with different credential sources must NOT be batched together")
		assert.Equal(t, pwSecret.BatchKey(), pwSecretSame.BatchKey(),
			"Apps with same credential source should be batched together")
	})
}

func Test_buildBatchCommitMessage(t *testing.T) {
	t.Run("Single app uses app's own message", func(t *testing.T) {
		writes := []*PendingWrite{
			{
				AppName: "ns/myapp",
				App: &ApplicationImages{
					WriteBackConfig: &WriteBackConfig{
						GitCommitMessage: "build: update myapp",
					},
				},
				ChangeList: []ChangeEntry{},
			},
		}
		msg := buildBatchCommitMessage(writes)
		assert.Equal(t, "build: update myapp", msg)
	})

	t.Run("Multiple apps get combined message", func(t *testing.T) {
		writes := []*PendingWrite{
			{
				AppName: "ns/app1",
				App: &ApplicationImages{
					WriteBackConfig: &WriteBackConfig{},
				},
				ChangeList: []ChangeEntry{
					{
						Image:  image.NewFromIdentifier("nginx"),
						OldTag: tag.NewImageTag("1.0", time.Now(), ""),
						NewTag: tag.NewImageTag("1.1", time.Now(), ""),
					},
				},
			},
			{
				AppName: "ns/app2",
				App: &ApplicationImages{
					WriteBackConfig: &WriteBackConfig{},
				},
				ChangeList: []ChangeEntry{
					{
						Image:  image.NewFromIdentifier("redis"),
						OldTag: tag.NewImageTag("6.0", time.Now(), ""),
						NewTag: tag.NewImageTag("7.0", time.Now(), ""),
					},
				},
			},
		}
		msg := buildBatchCommitMessage(writes)
		assert.Contains(t, msg, "batch update of 2 application(s)")
		assert.Contains(t, msg, "ns/app1")
		assert.Contains(t, msg, "ns/app2")
		assert.Contains(t, msg, "nginx")
		assert.Contains(t, msg, "redis")
	})
}
