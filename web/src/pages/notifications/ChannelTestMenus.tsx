import { useState } from "react";
import { sendNotificationSample, startNotificationTestFire } from "../../api/client";
import type { NotificationChannel, NotificationSampleType, NotificationTestFireType } from "../../api/types";
import { SAMPLE_TYPES, TEST_FIRE_HINT, TEST_FIRE_TYPES, runSample, runTestFire } from "./channelModel";

const SELECT =
  "rounded-lg border border-border bg-bg px-2 py-1.5 text-sm text-text outline-none focus:border-primary disabled:opacity-60";

/** A dropdown that runs the picked option and shows its plain-language
 *  result under it. */
function ActionDropdown<T extends string>({
  label,
  placeholder,
  options,
  run,
  title,
}: {
  label: string;
  placeholder: string;
  options: { value: T; label: string }[];
  run: (value: T) => Promise<string>;
  title?: string;
}) {
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState("");

  async function onPick(value: T) {
    setBusy(true);
    setResult("Sending…");
    setResult(await run(value));
    setBusy(false);
  }

  return (
    <span className="inline-flex max-w-56 flex-col items-end gap-1">
      <select
        value=""
        disabled={busy}
        aria-label={label}
        {...(title ? { title } : {})}
        className={SELECT}
        onChange={(e) => { if (e.target.value) void onPick(e.target.value as T); }}
      >
        <option value="">{placeholder}</option>
        {options.map((o) => <option key={o.value} value={o.value}>{o.label}</option>)}
      </select>
      <span role="status" aria-live="polite" className="text-right text-xs text-text-subtle">{result}</span>
    </span>
  );
}

/** "Send sample" and "Test fire" for one Teams channel. */
export function ChannelTestMenus({
  channel,
  sendSample = sendNotificationSample,
  startTestFire = startNotificationTestFire,
}: {
  channel: NotificationChannel;
  sendSample?: typeof sendNotificationSample;
  startTestFire?: typeof startNotificationTestFire;
}) {
  return (
    <>
      <ActionDropdown<NotificationSampleType>
        label={`Send a sample card to ${channel.name}`}
        placeholder="Send sample…"
        options={SAMPLE_TYPES}
        run={(type) => runSample(sendSample, channel.id, type)}
      />
      <ActionDropdown<NotificationTestFireType>
        label={`Test fire an alert to ${channel.name}`}
        placeholder="Test fire…"
        title={TEST_FIRE_HINT}
        options={TEST_FIRE_TYPES}
        run={(type) => runTestFire(startTestFire, channel.id, type)}
      />
    </>
  );
}
