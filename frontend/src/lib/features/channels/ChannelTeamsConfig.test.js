import { fireEvent, render, screen } from '@testing-library/svelte';
import { tick } from 'svelte';
import { describe, expect, it, vi } from 'vitest';

vi.mock('../../stores/i18n.svelte.js', () => ({
  t: (key) => key,
}));

import ChannelTeamsConfig from './ChannelTeamsConfig.svelte';

const workspaces = [
  { id: 3, name: 'Support' },
  { id: 7, name: 'Operations' },
];

describe('ChannelTeamsConfig workspace mapping', () => {
  it('lists workspaces by name and saves the selected one as its numeric id', async () => {
    const formData = {
      tenant_id: 'tenant',
      client_id: 'client',
      client_secret: '',
      secret_stored: true,
      team_id: 'team',
      channel_graph_id: '19:chan@thread.tacv2',
      workspace_id: 0,
      initial_status_id: 0,
      webhook_secret: '',
      webhook_secret_stored: true,
      base_url: '',
      token_url: '',
      direction: 'both',
      enabled: false,
    };
    const { component } = render(ChannelTeamsConfig, {
      props: { channelId: 3, formData, workspaces },
    });

    const trigger = screen.getByRole('combobox', { name: 'channel.teamsWorkspaceId' });
    await fireEvent.click(trigger);
    await tick();

    const options = screen.getAllByTestId('teams-workspace-id-option');
    const labels = options.map((o) => o.textContent.trim());
    expect(labels).toEqual(expect.arrayContaining(['Support', 'Operations']));

    const operations = options.find((o) => o.textContent.includes('Operations'));
    await fireEvent.click(operations);

    expect(trigger).toHaveTextContent('Operations');
    expect(component.getConfig().teams_workspace_id).toBe(7);
  });
});
