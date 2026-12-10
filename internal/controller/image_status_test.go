package controller

import (
	"context"
	"testing"

	"github.com/onsi/gomega"

	logicv1 "github.com/kubesmarts/logic-operator/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	testDigestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testDigestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestParseImageDigest(t *testing.T) {
	tests := []struct {
		name    string
		imageID string
		want    string
	}{
		{"docker-pullable", "docker-pullable://quay.io/kubesmarts/img@" + testDigestA, testDigestA},
		{"repo reference", "quay.io/kubesmarts/img@" + testDigestA, testDigestA},
		{"containerd digest only", testDigestA, testDigestA},
		{"scheme with digest only", "containerd://" + testDigestA, testDigestA},
		{"empty", "", ""},
		{"no digest", "docker://abc123", ""},
		{"short digest", "quay.io/img@sha256:abc", ""},
		{"uppercase hex", "quay.io/img@sha256:" + "A" + testDigestA[len("sha256:A"):], ""},
		{"other algorithm", "quay.io/img@sha512:" + testDigestA[len("sha256:"):], ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gomega.NewWithT(t).Expect(parseImageDigest(tt.imageID)).To(gomega.Equal(tt.want))
		})
	}
}

func imagePod(name, container, image, imageID string, ready bool) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: container, Image: image}}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
			{Name: container, ImageID: imageID, Ready: ready},
		}},
	}
}

func TestAgreedImageDigest(t *testing.T) {
	const container, image = "app", "repo/app:1"

	t.Run("all pods agree", func(t *testing.T) {
		pods := []corev1.Pod{
			imagePod("a", container, image, "repo/app@"+testDigestA, true),
			imagePod("b", container, image, "docker-pullable://repo/app@"+testDigestA, true),
		}
		gomega.NewWithT(t).Expect(agreedImageDigest(pods, container, image, true)).To(gomega.Equal(testDigestA))
	})
	t.Run("mixed digests are not recorded", func(t *testing.T) {
		pods := []corev1.Pod{
			imagePod("a", container, image, "repo/app@"+testDigestA, true),
			imagePod("b", container, image, "repo/app@"+testDigestB, true),
		}
		gomega.NewWithT(t).Expect(agreedImageDigest(pods, container, image, true)).To(gomega.BeEmpty())
	})
	t.Run("pods of an older image are ignored", func(t *testing.T) {
		pods := []corev1.Pod{
			imagePod("old", container, "repo/app:0", "repo/app@"+testDigestB, true),
			imagePod("new", container, image, "repo/app@"+testDigestA, true),
		}
		gomega.NewWithT(t).Expect(agreedImageDigest(pods, container, image, true)).To(gomega.Equal(testDigestA))
	})
	t.Run("unready pods are ignored when readiness is required", func(t *testing.T) {
		pods := []corev1.Pod{
			imagePod("a", container, image, "repo/app@"+testDigestA, true),
			imagePod("b", container, image, "repo/app@"+testDigestB, false),
		}
		g := gomega.NewWithT(t)
		g.Expect(agreedImageDigest(pods, container, image, true)).To(gomega.Equal(testDigestA))
		g.Expect(agreedImageDigest(pods, container, image, false)).To(gomega.BeEmpty())
	})
	t.Run("terminating pods are ignored", func(t *testing.T) {
		now := metav1.Now()
		terminating := imagePod("a", container, image, "repo/app@"+testDigestB, true)
		terminating.DeletionTimestamp = &now
		pods := []corev1.Pod{terminating, imagePod("b", container, image, "repo/app@"+testDigestA, true)}
		gomega.NewWithT(t).Expect(agreedImageDigest(pods, container, image, true)).To(gomega.Equal(testDigestA))
	})
	t.Run("unparsable imageID yields no digest", func(t *testing.T) {
		pods := []corev1.Pod{imagePod("a", container, image, "docker://abc", true)}
		gomega.NewWithT(t).Expect(agreedImageDigest(pods, container, image, true)).To(gomega.BeEmpty())
	})
	t.Run("no pods", func(t *testing.T) {
		gomega.NewWithT(t).Expect(agreedImageDigest(nil, container, image, true)).To(gomega.BeEmpty())
	})
}

func TestResolveImageStatus(t *testing.T) {
	g := gomega.NewWithT(t)

	image, digest := resolveImageStatus("img:1", testDigestA, "img:1", testDigestB)
	g.Expect(image).To(gomega.Equal("img:1"))
	g.Expect(digest).To(gomega.Equal(testDigestB))

	// Nothing observed: the recorded digest is kept for the same image.
	image, digest = resolveImageStatus("img:1", testDigestA, "img:1", "")
	g.Expect(image).To(gomega.Equal("img:1"))
	g.Expect(digest).To(gomega.Equal(testDigestA))

	// Nothing observed for a new image: the old digest would be misleading.
	image, digest = resolveImageStatus("img:1", testDigestA, "img:2", "")
	g.Expect(image).To(gomega.Equal("img:2"))
	g.Expect(digest).To(gomega.BeEmpty())
}

func TestUpdateStatusDeployment_RecordsRuntimeImageAndDigest(t *testing.T) {
	g := gomega.NewWithT(t)
	ctx := context.Background()
	scheme := runtime.NewScheme()
	g.Expect(clientgoscheme.AddToScheme(scheme)).To(gomega.Succeed())
	g.Expect(logicv1.AddToScheme(scheme)).To(gomega.Succeed())
	rt := &logicv1.LogicFlowRuntime{ObjectMeta: metav1.ObjectMeta{Name: "rt", Namespace: "ns"}}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "rt", Namespace: "ns"},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: ContainerNameRunner, Image: "repo/runner:1"}},
		}}},
	}
	pod := imagePod("rt-pod", ContainerNameRunner, "repo/runner:1", "docker-pullable://repo/runner@"+testDigestA, true)
	pod.Namespace = "ns"
	pod.Labels = SelectorLabels("rt")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(deployment, &pod).Build()

	r := &LogicFlowRuntimeReconciler{Client: c, Scheme: scheme}
	g.Expect(r.updateStatusDeployment(ctx, rt)).To(gomega.Succeed())
	g.Expect(rt.Status.Image).To(gomega.Equal("repo/runner:1"))
	g.Expect(rt.Status.ImageDigest).To(gomega.Equal(testDigestA))

	// No pod reports a digest anymore: the recorded value is kept.
	g.Expect(c.Delete(ctx, &pod)).To(gomega.Succeed())
	g.Expect(r.updateStatusDeployment(ctx, rt)).To(gomega.Succeed())
	g.Expect(rt.Status.ImageDigest).To(gomega.Equal(testDigestA))
}

func TestDBMigrator_RecordsImageAndDigest(t *testing.T) {
	g := gomega.NewWithT(t)
	ctx := context.Background()
	comp, c := newDBMigratorComponent(t)
	plat := testMigrationPlatform(testDatastore("runtime", logicv1.DBMigrationStrategyJob), logicv1.DatastoreSpec{})

	g.Expect(comp.Reconcile(ctx, plat)).To(gomega.Succeed())
	jobs := listMigrationJobs(t, c)
	g.Expect(jobs).To(gomega.HaveLen(1))
	wantImage := containerImage(&jobs[0].Spec.Template.Spec, MigrationContainerName)
	g.Expect(wantImage).NotTo(gomega.BeEmpty())

	g.Expect(comp.UpdateStatus(ctx, plat)).To(gomega.Succeed())
	g.Expect(plat.Status.DBMigrator.Migrations).To(gomega.HaveLen(1))
	g.Expect(plat.Status.DBMigrator.Migrations[0].Image).To(gomega.Equal(wantImage))
	g.Expect(plat.Status.DBMigrator.Migrations[0].ImageDigest).To(gomega.BeEmpty())

	finishMigrationJob(t, c, &jobs[0], true, "")
	pod := &corev1.Pod{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: jobs[0].Namespace, Name: jobs[0].Name + "-pod"}, pod)).To(gomega.Succeed())
	podStatus := pod.Status
	podStatus.ContainerStatuses[0].ImageID = "docker-pullable://repo/migrator@" + testDigestA
	pod.Spec.Containers = []corev1.Container{{Name: MigrationContainerName, Image: wantImage}}
	g.Expect(c.Update(ctx, pod)).To(gomega.Succeed())
	pod.Status = podStatus
	g.Expect(c.Status().Update(ctx, pod)).To(gomega.Succeed())

	g.Expect(comp.UpdateStatus(ctx, plat)).To(gomega.Succeed())
	g.Expect(plat.Status.DBMigrator.Migrations[0].Phase).To(gomega.Equal(logicv1.MigrationPhaseSucceeded))
	g.Expect(plat.Status.DBMigrator.Migrations[0].ImageDigest).To(gomega.Equal(testDigestA))

	// The Job and its pods are gone after the TTL: the recorded digest survives.
	g.Expect(c.Delete(ctx, pod)).To(gomega.Succeed())
	g.Expect(c.Delete(ctx, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: jobs[0].Name, Namespace: jobs[0].Namespace}})).To(gomega.Succeed())
	g.Expect(comp.UpdateStatus(ctx, plat)).To(gomega.Succeed())
	g.Expect(plat.Status.DBMigrator.Migrations[0].ImageDigest).To(gomega.Equal(testDigestA))
	g.Expect(plat.Status.DBMigrator.Migrations[0].Image).To(gomega.Equal(wantImage))

	// A new image creates a new Job: the digest of the previous one is reset.
	plat.Spec.DBMigrator = &logicv1.DBMigratorSpec{Application: logicv1.ApplicationSpec{Image: "repo/migrator:next"}}
	g.Expect(comp.UpdateStatus(ctx, plat)).To(gomega.Succeed())
	g.Expect(plat.Status.DBMigrator.Migrations[0].Image).To(gomega.Equal("repo/migrator:next"))
	g.Expect(plat.Status.DBMigrator.Migrations[0].ImageDigest).To(gomega.BeEmpty())
}
