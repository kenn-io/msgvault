import type { ExploreGroupOverview } from './models';

/** More buckets than this would be drawn thinner than a pixel. */
const MAX_BUCKETS = 1200;

/**
 * Fills the gaps between the first and last bucket. A message can carry any
 * date, so a range that is too long or not a plain date keeps its own buckets.
 */
export function bucketSeries(activity: ExploreGroupOverview['activity']): ExploreGroupOverview['activity'] {
  if (!activity.length) return [];
  const counts = new Map(activity.map(item => [item.bucket, item.count]));
  const first = activity[0]!.bucket, last = activity.at(-1)!.bucket;
  if (![first, last].every((bucket) => /^\d{4}-\d{2}(?:-\d{2})?$/.test(bucket))) return activity;
  const daily = first.length === 10;
  const date = new Date(`${first}${daily ? '' : '-01'}T00:00:00Z`);
  if (Number.isNaN(date.getTime())) return activity;
  const result = [];
  while (result.length < MAX_BUCKETS) {
    const bucket = date.toISOString().slice(0, daily ? 10 : 7);
    result.push({ bucket, count: counts.get(bucket) ?? 0 });
    if (bucket >= last) return result;
    if (daily) date.setUTCDate(date.getUTCDate() + 1);
    else date.setUTCMonth(date.getUTCMonth() + 1);
  }
  return activity;
}
