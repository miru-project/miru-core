package db

import (
	"context"

	"github.com/miru-project/miru-core/ent"
	"github.com/miru-project/miru-core/ent/detail"
	"github.com/miru-project/miru-core/ent/tracker"
	"github.com/miru-project/miru-core/ext"
)

// UpsertTracker creates or updates a tracker and links it to the detail. A
// detail has one per provider: a link to another title there is replaced.
func UpsertTracker(detailUrl string, pkg string, t *ent.Tracker) (*ent.Tracker, error) {
	ctx := context.Background()
	tx, err := ext.EntClient().Tx(ctx)
	if err != nil {
		return nil, err
	}
	saved, err := upsertTracker(ctx, tx.Client(), detailUrl, pkg, t)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return saved.Unwrap(), nil
}

func upsertTracker(ctx context.Context, client *ent.Client, detailUrl string, pkg string, t *ent.Tracker) (*ent.Tracker, error) {
	d, err := client.Detail.Query().Where(detail.Package(pkg), detail.DetailUrl(detailUrl)).Only(ctx)
	if err != nil {
		return nil, err
	}

	others, err := client.Tracker.Query().
		Where(
			tracker.ProviderEQ(t.Provider),
			tracker.TrackerIDNEQ(t.TrackerID),
			tracker.HasDetailsWith(detail.ID(d.ID)),
		).All(ctx)
	if err != nil {
		return nil, err
	}
	for _, other := range others {
		if err := unlinkTracker(ctx, client, d, other); err != nil {
			return nil, err
		}
	}

	saved, err := client.Tracker.Query().
		Where(
			tracker.TrackerID(t.TrackerID),
			tracker.ProviderEQ(t.Provider),
		).Only(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, err
	}
	if saved == nil {
		saved, err = client.Tracker.Create().
			SetTrackerID(t.TrackerID).
			SetProvider(t.Provider).
			SetStatus(t.Status).
			SetProgress(t.Progress).
			SetNillableScoreExact(t.ScoreExact).
			SetLists(t.Lists).
			SetNillableStartDate(t.StartDate).
			SetNillableFinishDate(t.FinishDate).
			SetNillableTotalProgress(t.TotalProgress).
			Save(ctx)
	} else {
		update := client.Tracker.UpdateOne(saved).
			SetStatus(t.Status).
			SetProgress(t.Progress).
			SetLists(t.Lists).
			// Replaced by the exact one, or taken back
			ClearScore().
			SetNillableStartDate(t.StartDate).
			SetNillableFinishDate(t.FinishDate).
			SetNillableTotalProgress(t.TotalProgress)
		if t.ScoreExact == nil {
			update.ClearScoreExact()
		} else {
			update.SetScoreExact(*t.ScoreExact)
		}
		saved, err = update.Save(ctx)
	}
	if err != nil {
		return nil, err
	}

	linked, err := saved.QueryDetails().Where(detail.ID(d.ID)).Exist(ctx)
	if err != nil {
		return nil, err
	}
	trackIds := d.TrackIds
	if trackIds == nil {
		trackIds = make(map[string]string)
	}
	trackIds[string(saved.Provider)] = saved.TrackerID
	update := client.Detail.UpdateOne(d).SetTrackIds(trackIds)
	if !linked {
		update.AddTrackers(saved)
	}
	return saved, update.Exec(ctx)
}

// unlinkTracker takes t off d, and deletes it when no detail is left.
func unlinkTracker(ctx context.Context, client *ent.Client, d *ent.Detail, t *ent.Tracker) error {
	if err := client.Tracker.UpdateOne(t).RemoveDetails(d).Exec(ctx); err != nil {
		return err
	}
	used, err := client.Detail.Query().
		Where(detail.HasTrackersWith(tracker.ID(t.ID))).
		Exist(ctx)
	if err != nil || used {
		return err
	}
	return client.Tracker.DeleteOne(t).Exec(ctx)
}

// DeleteTracker (Unlink) removes a tracker relationship.
// If no more details are connected to the tracker, it deletes the tracker record.
func DeleteTracker(detailUrl string, pkg string, provider string) error {
	client := ext.EntClient()
	ctx := context.Background()

	d, err := client.Detail.Query().Where(detail.Package(pkg), detail.DetailUrl(detailUrl)).Only(ctx)
	if err != nil {
		return err
	}

	// More than one: links from before UpsertTracker replaced them
	linked, err := client.Tracker.Query().
		Where(
			tracker.ProviderEQ(tracker.Provider(provider)),
			tracker.HasDetailsWith(detail.ID(d.ID)),
		).All(ctx)
	if err != nil {
		return err
	}
	for _, t := range linked {
		if err := unlinkTracker(ctx, client, d, t); err != nil {
			return err
		}
	}

	if _, ok := d.TrackIds[provider]; ok {
		delete(d.TrackIds, provider)
		return client.Detail.UpdateOne(d).SetTrackIds(d.TrackIds).Exec(ctx)
	}
	return nil
}

// DeleteTrackerByTrackerId deletes a tracker and its associated cache (Track).
// It also removes the tracker ID from the TrackIds map of all associated details.
func DeleteTrackerByTrackerId(trackerId string, provider string) error {
	client := ext.EntClient()
	ctx := context.Background()

	// Find all details associated with this tracker
	details, err := client.Detail.Query().
		Where(detail.HasTrackersWith(
			tracker.TrackerID(trackerId),
			tracker.ProviderEQ(tracker.Provider(provider)),
		)).
		All(ctx)

	if err == nil {
		for _, d := range details {
			if d.TrackIds != nil {
				delete(d.TrackIds, provider)
				client.Detail.UpdateOne(d).
					SetTrackIds(d.TrackIds).
					Exec(ctx)
			}
		}
	}

	// Delete from Tracker
	_, err = client.Tracker.Delete().
		Where(
			tracker.TrackerID(trackerId),
			tracker.ProviderEQ(tracker.Provider(provider)),
		).Exec(ctx)
	if err != nil {
		return err
	}

	// Delete from Track cache if it exists
	return DeleteTrack(trackerId, provider)
}
