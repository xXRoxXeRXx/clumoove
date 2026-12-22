import { Banner } from '@astryxdesign/core/Banner';

export type MessageState = { text: string; type: 'success' | 'error' | 'info' } | null;

export function MessageBanner({ message }: { message: MessageState }) {
  if (!message) return null;
  return (
    <div role={message.type === 'error' ? 'alert' : 'status'}>
      <Banner status={message.type} title={message.text} />
    </div>
  );
}
