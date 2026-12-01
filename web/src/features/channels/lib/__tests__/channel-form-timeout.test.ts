/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { describe, expect, test } from 'vitest'

import {
  buildSettingJSON,
  CHANNEL_FORM_DEFAULT_VALUES,
  transformChannelToFormDefaults,
} from '../channel-form'

type ChannelFormSource = Parameters<typeof transformChannelToFormDefaults>[0]

describe('channel form timeout_seconds', () => {
  test('buildSettingJSON includes a positive per-channel timeout', () => {
    const setting = JSON.parse(
      buildSettingJSON({
        ...CHANNEL_FORM_DEFAULT_VALUES,
        timeout_seconds: 600,
      })
    ) as Record<string, unknown>
    expect(setting.timeout_seconds).toBe(600)
  })

  test('buildSettingJSON omits a zero per-channel timeout', () => {
    const setting = JSON.parse(
      buildSettingJSON({
        ...CHANNEL_FORM_DEFAULT_VALUES,
        timeout_seconds: 0,
      })
    ) as Record<string, unknown>
    expect(setting).not.toHaveProperty('timeout_seconds')
  })

  test('transformChannelToFormDefaults reads the saved timeout override', () => {
    const values = transformChannelToFormDefaults({
      setting: JSON.stringify({ timeout_seconds: 600 }),
      channel_info: {
        is_multi_key: false,
        multi_key_mode: 'random',
        multi_key_limit_patterns: [],
      },
    } as unknown as ChannelFormSource)
    expect(values.timeout_seconds).toBe(600)
  })
})
