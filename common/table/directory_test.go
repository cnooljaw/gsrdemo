package table

import (
	"testing"
	"time"
)

// TestReconcileReservations 保护已入座的确认、未入座的释放和换登录失败后的原路由。
func TestReconcileReservations(t *testing.T) {
	now := time.Now()
	deadline := now.Add(time.Second)
	d := NewDirectory[int](3)
	const id = ID("table-1")
	d.Add(id, 42)
	joined := Member{1, "one", "joined"}
	original := Member{2, "old", "original"}
	replacement := Member{2, "new", "unconfirmed"}
	unjoined := Member{3, "three", "empty"}
	for _, member := range []Member{joined, original, unjoined} {
		if !d.Reserve(id, member, deadline) {
			t.Fatalf("成员 %d 未能预留座位", member.UserID)
		}
	}
	actual := []Member{joined, original}
	d.Reconcile(id, actual, now)
	if !d.Reserve(id, replacement, deadline) || d.Release(id, original) {
		t.Fatal("旧成员可以释放新登录的预留")
	}
	if d.Pick(4) != "" || d.Pick(original.UserID) != id {
		t.Fatal("已满的桌应该只允许原成员恢复")
	}
	if !d.Reconcile(id, actual, deadline) ||
		!d.Check(id, joined, deadline) || !d.Check(id, original, deadline) ||
		d.Check(id, replacement, deadline) || d.TableFor(unjoined.UserID) != "" ||
		d.Pick(4) != id {
		t.Fatal("预留到期后没有恢复原路由和可加入的空位")
	}
}

// TestReconcileEmptyTable 保护未入座的空桌在预留到期后从目录和选桌索引中消失。
func TestReconcileEmptyTable(t *testing.T) {
	now := time.Now()
	d := NewDirectory[int](4)
	const id = ID("table-1")
	d.Add(id, 42)
	member := Member{1, "login", "pending"}
	if !d.Reserve(id, member, now) || !d.Reconcile(id, nil, now.Add(-time.Millisecond)) {
		t.Fatal("预留未到期即删除了牌桌")
	}
	if d.Reconcile(id, nil, now) || d.Len() != 0 || d.TableFor(member.UserID) != "" || d.Pick(2) != "" {
		t.Fatal("过期后仍保留空桌、路由或选桌索引")
	}
}

// TestSealedTableKeepsOriginalRoute 保护封桌后原成员仍能重登，释放后的空位不进入选桌索引。
func TestSealedTableKeepsOriginalRoute(t *testing.T) {
	d := NewDirectory[int](4)
	const id = ID("table-1")
	d.Add(id, 42)
	member := Member{1, "login", "current"}
	leaving := Member{2, "leaving", "seat-2"}
	newMember := Member{3, "another", "seat-3"}
	deadline := time.Now().Add(time.Minute)
	if !d.Reserve(id, member, deadline) || !d.Reserve(id, leaving, deadline) {
		t.Fatal("无法准备两个成员")
	}
	d.SetSealed(id, true)
	if !d.Release(id, leaving) || d.Pick(newMember.UserID) != "" || d.Reserve(id, newMember, deadline) {
		t.Fatal("封桌释放空位后接纳了新成员")
	}
	if d.Pick(member.UserID) != id || !d.Reserve(id, member, deadline) {
		t.Fatal("封桌阻止原成员重登")
	}
}
