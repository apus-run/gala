package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/apus-run/gala/components/fileserver"
	"github.com/apus-run/gala/components/fileserver/filestore"
	driver "github.com/apus-run/gala/components/fileserver/objectstore/s3"
	"github.com/apus-run/gala/components/workflows"
	"github.com/apus-run/gala/components/workflows/contrib/approval"
	"github.com/apus-run/gala/components/workflows/contrib/humantask"
	"github.com/apus-run/gala/components/workflows/store"
	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"gorm.io/gorm"
)

func TestT11BusinessRetention(t *testing.T) {
	ctx := t.Context()
	objects := retentionObjectsForTest(t)
	f := prepareRevision(t, workflows.WithPurgeData())
	a := f.app
	check(t, a.submitRevision(ctx, f.revision.ID, "v2"))
	check(t, f.advance(ctx))
	check(t, f.vote(ctx, auditor, approval.Approve, approval.OpenState))
	check(t, f.vote(ctx, expert, approval.Approve, approval.Approved))
	grants := grantsForVersion(t, a.db, "v2")
	if len(grants) != 3 {
		t.Fatalf("expected three V2 grants, got %+v", grants)
	}
	roundID := grants[0].RoundID
	retained := readRetainedHistory(t, a, f.handle.ID(), grants)
	oldGrants := grantsForVersion(t, a.db, "v1")
	if len(oldGrants) == 0 {
		t.Fatal("fixture must also contain V1 tasks")
	}
	if len(retained.Decisions) == 0 {
		t.Fatal("fixture has no V2 decisions")
	}
	materialKey, archiveKey := reviewMaterialObject(roundID), reviewAuditObject(roundID)
	const material = "test-only approved V2 material"
	check(t, objects.Upload(ctx, materialKey, strings.NewReader(material)))
	loss := &lostRetentionAck{reviewRetentionObjects: objects}
	job, err := newReviewRetentionJob(ctx, a, loss)
	check(t, err)
	now := time.Now().UTC().Truncate(time.Second)
	fileDue, auditDue, historyDue := now.Add(24*time.Hour), now.Add(48*time.Hour), now.Add(72*time.Hour)
	if err := job.schedule(ctx, roundID, fileDue, auditDue, historyDue); !errors.Is(err, approval.ErrConflict) {
		t.Fatalf("scheduled history while the workflow was still live: %v", err)
	}
	check(t, f.advance(ctx))
	check(t, job.schedule(ctx, roundID, fileDue, auditDue, historyDue))
	run, found, err := a.client.Find(ctx, f.handle.ID())
	check(t, err)
	if !found || run.Status != workflows.StatusCompleted || !run.Purged {
		t.Fatalf("expected a completed and purged run, got %+v", run)
	}
	pruned, err := a.persistence.Prune(ctx, store.PruneRequest{Before: run.FinishedAt.Add(time.Second), Limit: 1})
	check(t, err)
	if pruned != 1 {
		t.Fatalf("engine pruned %d runs, want 1", pruned)
	}

	plan := func() reviewRetention {
		t.Helper()
		var stored reviewRetention
		check(t, a.db.WithContext(ctx).Take(&stored, "round_id = ?", roundID).Error)
		return stored
	}
	var event reviewAuditEvent
	check(t, a.db.WithContext(ctx).Take(&event, "round_id = ?", roundID).Error)
	if event.RunID != f.handle.ID() || event.Material != "v2" || event.Outcome != approval.Approved {
		t.Fatalf("unexpected audit event: %+v", event)
	}
	eventJSON, err := json.Marshal(event)
	check(t, err)
	assertHistory := func() {
		t.Helper()
		if got := readRetainedHistory(t, a, f.handle.ID(), grants); !reflect.DeepEqual(got, retained) {
			t.Fatalf("retention changed task or decision history: %+v", got)
		}
		receipt, err := a.approvals.Get(ctx, owner.TenantID, roundID)
		check(t, err)
		if receipt.State != approval.Approved || receipt.Revision != event.Revision {
			t.Fatalf("retention changed the approval round: %+v", receipt)
		}
	}
	assertHotAudit := func() {
		t.Helper()
		var hot reviewAuditEvent
		check(t, a.db.WithContext(ctx).Take(&hot, "round_id = ?", roundID).Error)
		if hot.RunID != event.RunID || hot.Outcome != event.Outcome || hot.Revision != event.Revision {
			t.Fatalf("retention changed the hot audit event: %+v", hot)
		}
	}

	check(t, job.sweep(ctx, roundID, fileDue.Add(-time.Second)))
	assertObjectContent(t, objects, materialKey, []byte(material))
	assertObjectMissing(t, objects, archiveKey)
	assertHotAudit()
	assertHistory()
	if got := plan(); got.FileRemoved || got.AuditArchived || got.HistoryRemoved {
		t.Fatalf("retention ran early: %+v", got)
	}

	loss.remove = true
	if err := job.sweep(ctx, roundID, fileDue); !errors.Is(err, errRetentionAckLost) {
		t.Fatalf("expected lost DELETE acknowledgment, got %v", err)
	}
	assertObjectMissing(t, objects, materialKey)
	if plan().FileRemoved {
		t.Fatal("recorded a delete whose acknowledgment was lost")
	}
	check(t, job.sweep(ctx, roundID, fileDue))
	if !plan().FileRemoved {
		t.Fatal("retry did not finalize the already removed object")
	}
	check(t, job.sweep(ctx, roundID, auditDue.Add(-time.Second)))
	assertObjectMissing(t, objects, archiveKey)
	assertHotAudit()
	assertHistory()

	loss.upload = true
	if err := job.sweep(ctx, roundID, auditDue); !errors.Is(err, errRetentionAckLost) {
		t.Fatalf("expected lost archive PUT acknowledgment, got %v", err)
	}
	assertObjectContent(t, objects, archiveKey, eventJSON)
	assertHotAudit()
	if plan().AuditArchived {
		t.Fatal("recorded an archive whose acknowledgment was lost")
	}
	check(t, job.sweep(ctx, roundID, auditDue))
	if !plan().AuditArchived || !loss.archiveAlreadyExisted {
		t.Fatal("retry did not verify the existing write-once archive")
	}
	err = a.db.WithContext(ctx).Take(&reviewAuditEvent{}, "round_id = ?", roundID).Error
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("archived audit event remained in the live table: %v", err)
	}
	check(t, job.sweep(ctx, roundID, historyDue.Add(-time.Second)))
	assertHistory()

	// Make the real task DELETE fail after the transaction has already
	// attempted to remove its decision and approval references.
	check(t, a.db.Exec("CREATE TABLE retention_test_holds (task_id varchar(40) PRIMARY KEY REFERENCES workflow_tasks(id) ON DELETE RESTRICT)").Error)
	var taskID string
	for _, task := range retained.Tasks {
		if task.Status == humantask.Submitted {
			taskID = task.ID
			break
		}
	}
	if taskID == "" {
		t.Fatal("fixture must have a submitted V2 task")
	}
	check(t, a.db.Exec("INSERT INTO retention_test_holds (task_id) VALUES (?)", taskID).Error)
	if err := job.sweep(ctx, roundID, historyDue); err == nil || !strings.Contains(strings.ToLower(err.Error()), "foreign key") {
		t.Fatalf("expected task DELETE to fail on the foreign key, got %v", err)
	}
	assertHistory()
	if plan().HistoryRemoved {
		t.Fatal("recorded a history deletion that was rolled back")
	}
	check(t, a.db.Exec("DELETE FROM retention_test_holds WHERE task_id = ?", taskID).Error)
	check(t, job.sweep(ctx, roundID, historyDue))
	check(t, job.sweep(ctx, roundID, historyDue))
	if !plan().HistoryRemoved {
		t.Fatal("retry did not finalize deletion of the expired history")
	}
	for _, task := range retained.Tasks {
		actor := humantask.Actor{TenantID: task.TenantID, UserID: task.AssigneeID}
		if _, err := a.tasks.GetTask(ctx, actor, task.ID); !errors.Is(err, humantask.ErrNotFound) {
			t.Fatalf("expired task remained: %v", err)
		}
		var decisions int64
		check(t, a.db.Table("workflow_decisions").Where("task_id = ?", task.ID).Count(&decisions).Error)
		if decisions != 0 {
			t.Fatalf("expired task retained %d decisions", decisions)
		}
	}
	if _, err := a.approvals.Get(ctx, owner.TenantID, roundID); !errors.Is(err, approval.ErrNotFound) {
		t.Fatalf("expired approval round remained: %v", err)
	}
	old := oldGrants[0]
	_, err = a.tasks.GetTask(ctx, humantask.Actor{TenantID: old.TenantID, UserID: old.UserID}, old.TaskID)
	check(t, err)
	assertApplication(t, a.db, roundID)
	assertObjectMissing(t, objects, materialKey)
	assertObjectContent(t, objects, archiveKey, eventJSON)
}

var errRetentionAckLost = errors.New("test: object operation acknowledgment lost")

type lostRetentionAck struct {
	reviewRetentionObjects
	remove, upload        bool
	archiveAlreadyExisted bool
}

func (s *lostRetentionAck) Remove(ctx context.Context, key string) error {
	err := s.reviewRetentionObjects.Remove(ctx, key)
	if s.remove && err == nil {
		s.remove = false
		return errRetentionAckLost
	}
	return err
}

func (s *lostRetentionAck) Upload(ctx context.Context, key string, r io.Reader, opts ...fileserver.UploadOpt) error {
	err := s.reviewRetentionObjects.Upload(ctx, key, r, opts...)
	if errors.Is(err, fileserver.ErrConflict) {
		s.archiveAlreadyExisted = true
	}
	if s.upload && err == nil {
		s.upload = false
		return errRetentionAckLost
	}
	return err
}

func assertObjectMissing(t *testing.T, objects reviewRetentionObjects, key string) {
	t.Helper()
	r, err := objects.Read(t.Context(), key)
	if r != nil {
		_ = r.Close()
	}
	if !errors.Is(err, fileserver.ErrNotFound) {
		t.Fatalf("object %s should be absent: %v", key, err)
	}
}

func assertObjectContent(t *testing.T, objects reviewRetentionObjects, key string, want []byte) {
	t.Helper()
	r, err := objects.Read(t.Context(), key)
	check(t, err)
	got, err := io.ReadAll(r)
	check(t, errors.Join(err, r.Close()))
	if !bytes.Equal(got, want) {
		t.Fatalf("object %s has unexpected contents", key)
	}
}

func retentionObjectsForTest(t *testing.T) reviewRetentionObjects {
	t.Helper()
	endpoint := os.Getenv("WORKFLOWS_RETENTION_S3_ENDPOINT")
	if endpoint == "" {
		t.Log("retention object backend: local filestore")
		s, err := filestore.New(t.TempDir())
		check(t, err)
		return s
	}
	access, secret := os.Getenv("WORKFLOWS_RETENTION_S3_ACCESS_KEY"), os.Getenv("WORKFLOWS_RETENTION_S3_SECRET_KEY")
	if access == "" || secret == "" {
		t.Fatal("explicit test S3 credentials are required")
	}
	client := awss3.New(awss3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true, RetryMaxAttempts: 1,
		HTTPClient: &http.Client{Timeout: 10 * time.Second},
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: access, SecretAccessKey: secret}, nil
		}),
	})
	bucket := aws.String("gala-t11-" + strings.ToLower(rand.Text()))
	_, err := client.CreateBucket(t.Context(), &awss3.CreateBucketInput{Bucket: bucket})
	check(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		pages := awss3.NewListObjectsV2Paginator(client, &awss3.ListObjectsV2Input{Bucket: bucket})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			check(t, err)
			for _, obj := range page.Contents {
				_, err := client.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: bucket, Key: obj.Key})
				check(t, err)
			}
		}
		_, err := client.DeleteBucket(ctx, &awss3.DeleteBucketInput{Bucket: bucket})
		check(t, err)
	})
	t.Log("retention object backend: real S3")
	s, err := driver.New(client, driver.Config{Bucket: *bucket})
	check(t, err)
	return s
}
