package k8s

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Opt-in like the console test, and for the same reason: what is being tested
// is what the kubelet does with output nobody has read yet when a command's
// stdout closes, which is to drop it. Read no faster than a registry takes a
// layer, a plain tar lost its last megabytes more often than not.
func TestK3sALargeLayerReadSlowlyArrivesWhole(t *testing.T) {
	if os.Getenv("YACHT_TEST_K3S") == "" {
		t.Skip("set YACHT_TEST_K3S=1 to run against the current disposable K3s cluster")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	o, err := New(ctx, Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("connect to K3s: %v", err)
	}
	if _, err := o.client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: BuildNamespace},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}

	const size = 20_000_003
	path := "blobs/sha256/" + strings.Repeat("ab", 32)
	pod, err := o.client.CoreV1().Pods(BuildNamespace).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "slow-layer-"},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name: pushContainer, Image: gitImage, Command: []string{"/bin/sh", "-euc"},
				Args: []string{fmt.Sprintf(`cd %s
mkdir -p blobs/sha256
head -c %d /dev/urandom > %s
sha256sum %s | cut -c1-64
touch /tmp/ready
sleep 600`, imageLayout, size, path, path)},
				ReadinessProbe: &corev1.Probe{
					ProbeHandler:  corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"test", "-f", "/tmp/ready"}}},
					PeriodSeconds: 1,
				},
				VolumeMounts: []corev1.VolumeMount{{Name: "image", MountPath: imageLayout}},
			}},
			Volumes: []corev1.Volume{{Name: "image", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		now := int64(0)
		if err := o.client.CoreV1().Pods(BuildNamespace).Delete(context.Background(), pod.Name,
			metav1.DeleteOptions{GracePeriodSeconds: &now}); err != nil {
			t.Errorf("delete the pod: %v", err)
		}
	})
	for ready := false; !ready; time.Sleep(500 * time.Millisecond) {
		p, err := o.client.CoreV1().Pods(BuildNamespace).Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		ready = len(p.Status.ContainerStatuses) == 1 && p.Status.ContainerStatuses[0].Ready
	}
	raw, err := o.client.CoreV1().Pods(BuildNamespace).GetLogs(pod.Name, &corev1.PodLogOptions{}).DoRaw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(string(raw))

	var wg sync.WaitGroup
	for reader := range 8 {
		wg.Go(func() {
			rc, _, err := podLayout{o: o, pod: pod.Name}.Open(ctx, path, size)
			if err != nil {
				t.Errorf("reader %d: %v", reader, err)
				return
			}
			defer rc.Close() //nolint:errcheck
			var n int64
			h, buf := sha256.New(), make([]byte, 32<<10)
			for err == nil {
				var m int
				m, err = io.ReadFull(rc, buf)
				h.Write(buf[:m])
				n += int64(m)
				time.Sleep(10 * time.Millisecond)
			}
			if n != size || (err != io.EOF && !errors.Is(err, io.ErrUnexpectedEOF)) {
				t.Errorf("reader %d: read %d of %d bytes: %v", reader, n, size, err)
			} else if got := hex.EncodeToString(h.Sum(nil)); got != want {
				t.Errorf("reader %d: read %s, and the layer is %s", reader, got, want)
			}
		})
	}
	wg.Wait()

	// Nothing may stay behind in the push step once a read is over.
	var left string
	for range 20 {
		var out syncBuffer
		if err := o.execInPush(ctx, pod.Name, []string{"ps", "-o", "comm"}, nil, &out); err != nil {
			t.Fatal(err)
		}
		if left = out.String(); !strings.Contains(left, "cat") {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Errorf("readers are still in the push step:\n%s", left)
}
