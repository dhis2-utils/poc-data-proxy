import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import React from 'react'
import { createRoot } from 'react-dom/client'
import { act } from 'react-dom/test-utils'
import { AccountsSettingsCard, SettingsPage } from './SettingsPage'
import { FakeApi } from '@/hubaccount/fakeApi'
import { ensureAdminEntries } from '@/hubs/adminEntry'
import { accountsValue } from '@/hubs/useHubs'

// React's act() outside a testing library.
;(
    globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }
).IS_REACT_ACT_ENVIRONMENT = true

// The fake central, with the groups and roles the card offers.
class Central extends FakeApi {
    async request(method: string, path: string, body?: unknown) {
        if (path.startsWith('/userGroups?')) {
            return {
                userGroups: ['G', 'Managers', 'Owners', 'Other'].map((id) => ({
                    id,
                    displayName: `Group ${id}`,
                })),
            }
        }
        if (path.startsWith('/userRoles?')) {
            return { userRoles: [{ id: 'R', displayName: 'Role R' }] }
        }
        const named =
            /^\/(programs|trackedEntityTypes|dataSets|trackedEntityAttributes)\?/.exec(
                path
            )
        if (named) {
            return { [named[1]]: [] }
        }
        return super.request(method, path, body)
    }
}

const mockCentral = { api: new Central() }
jest.mock('@/api/useApi', () => ({ useApi: () => mockCentral.api }))

const LOCKED =
    'Change who is in this group in the Users app, not the group itself'

const render = async () => {
    const div = document.createElement('div')
    const client = new QueryClient({
        defaultOptions: { queries: { retry: false } },
    })
    act(() => {
        createRoot(div).render(
            <QueryClientProvider client={client}>
                <AccountsSettingsCard />
            </QueryClientProvider>
        )
    })
    for (let i = 0; i < 40 && !div.textContent?.includes('Save'); i++) {
        await act(() => new Promise((r) => setTimeout(r, 5)))
    }
    return div
}

const count = (text: string, part: string) => text.split(part).length - 1

// A hub managers or hub owners group, once named, is not changed: central shares move
// keys, settings, tokens and registry entries with it, and none of that would follow.
describe('the hub managers and hub owners groups', () => {
    beforeEach(() => {
        mockCentral.api = new Central()
        mockCentral.api.protect('facility-hub-admin', 'accounts')
        mockCentral.api.superuser = true
    })

    it('show as fixed once named', async () => {
        mockCentral.api.store['facility-hub-admin'] = {
            accounts: {
                group: 'G',
                role: 'R',
                managers: 'Managers',
                owners: 'Owners',
            },
        }
        const div = await render()
        const text = div.textContent ?? ''
        expect(count(text, LOCKED)).toBe(2)
        // The two groups only: the hub accounts group and role stay open.
        expect(div.querySelectorAll('.root.disabled')).toHaveLength(2)
        expect(text).toContain('Group Managers')
        expect(text).toContain('Group Owners')
        // Saving again, unchanged, shares again (a hub's "dropped groups" warning).
        const save = [...div.querySelectorAll('button')].find(
            (b) => b.textContent === 'Save'
        )
        expect(save?.disabled).toBe(false)
    })

    it('can be chosen while not named', async () => {
        mockCentral.api.store['facility-hub-admin'] = {
            accounts: { group: 'G', role: 'R', managers: 'Managers' },
        }
        expect(count((await render()).textContent ?? '', LOCKED)).toBe(1)
        mockCentral.api.store['facility-hub-admin'] = {
            accounts: { group: 'G', role: 'R' },
        }
        const div = await render()
        expect(count(div.textContent ?? '', LOCKED)).toBe(0)
        expect(div.querySelectorAll('.root.disabled')).toHaveLength(0)
    })

    // Country-wide settings: hub managers who are not superusers do not see them.
    it('are not shown to other users', async () => {
        mockCentral.api.superuser = false
        mockCentral.api.store['facility-hub-admin'] = {
            accounts: { group: 'G', role: 'R', managers: 'Managers' },
        }
        const div = await render()
        expect(div.textContent).toBe('')
    })

    it('stay as central has them when saved', () => {
        const latest = {
            group: 'G',
            role: 'R',
            managers: 'Managers',
            owners: 'Owners',
        }
        // A page loaded before they were named, or changed by hand.
        expect(
            accountsValue(
                { group: 'G2', role: 'R2', managers: 'Other', owners: '' },
                latest
            )
        ).toEqual({
            group: 'G2',
            role: 'R2',
            managers: 'Managers',
            owners: 'Owners',
        })
        // Named for the first time.
        expect(
            accountsValue(
                { group: 'G', role: 'R', managers: 'Managers', owners: '' },
                { group: 'G', role: 'R' }
            )
        ).toEqual({ group: 'G', role: 'R', managers: 'Managers' })
        expect(
            accountsValue(
                { group: 'G', role: 'R', managers: '', owners: '' },
                null
            )
        ).toEqual({ group: 'G', role: 'R' })
    })
})

const settle = async () => {
    for (let i = 0; i < 15; i++) {
        await act(() => new Promise((r) => setTimeout(r, 3)))
    }
}

const clickIn = async (card: ParentNode, label: string) => {
    const b = [...card.querySelectorAll('button')].find(
        (x) => x.textContent === label
    )
    act(() => b!.click())
    await settle()
}

describe('naming the hub managers group', () => {
    const NOT_SHARED = 'Not yet shared with the hub managers group'
    beforeEach(() => {
        mockCentral.api = new Central()
        mockCentral.api.protect('facility-hub-admin', 'accounts')
        mockCentral.api.superuser = true
    })

    // Cut short, it says what is missing, and the next save shares it (review O-33).
    it('shows what is not shared yet, and shares it at the next save', async () => {
        const api = mockCentral.api
        await ensureAdminEntries(api)
        api.store['facility-hub-admin'].accounts = {
            group: 'G',
            role: 'R',
            managers: 'Managers',
        }
        const div = await render()
        await settle()
        expect(div.textContent).toContain(NOT_SHARED)
        expect(div.textContent).toContain('facility-hub-admin/release')
        await clickIn(div, 'Save')
        expect(div.textContent).not.toContain(NOT_SHARED)
        expect(api.sharing['meta-facility-hub-admin-release']).toMatchObject({
            object: {
                userGroupAccesses: [{ id: 'Managers', access: 'rw------' }],
            },
        })
    })

    // Someone who made the entry first would name their own group (review O-39).
    it('does not take it from an entry someone else made', async () => {
        const api = mockCentral.api
        api.addUser('SomeoneElse')
        api.store['facility-hub-admin'] = {
            accounts: { group: 'G', role: 'R', managers: 'Other' },
        }
        api.creators['facility-hub-admin/accounts'] = 'SomeoneElse'
        const div = await render()
        expect(div.textContent).not.toContain('Group Other')
        expect(div.querySelectorAll('.root.disabled')).toHaveLength(0)
    })
})

describe('the settings of every hub', () => {
    const config = (key: string) =>
        mockCentral.api.entry('facility-hub-config', key)
    const open = async (client = new QueryClient()) => {
        const div = document.createElement('div')
        act(() => {
            createRoot(div).render(
                <QueryClientProvider client={client}>
                    <SettingsPage />
                </QueryClientProvider>
            )
        })
        await settle()
        return (title: string) =>
            [...div.querySelectorAll('h2')].find(
                (h) => h.textContent === title
            )!.parentElement!
    }
    beforeEach(() => {
        mockCentral.api = new Central()
        mockCentral.api.protect('facility-hub-admin', 'accounts')
        mockCentral.api.superuser = true
        mockCentral.api.store['facility-hub-admin'] = {
            accounts: { group: 'G', role: 'R' },
        }
    })

    // The page writes what the user changed, not all it once read (review O-32).
    it("keep another manager's change when saved from an older page", async () => {
        const api = mockCentral.api
        api.store['facility-hub-config'] = {
            retention: { defaultMonths: 0, programs: {} },
        }
        api.protect('facility-hub-config', 'retention')
        const card = (await open())('Tracker retention')
        api.store['facility-hub-config'].retention = {
            defaultMonths: 24,
            programs: { P1: 12 },
        }
        await clickIn(card, 'Save')
        expect(card.textContent).toContain('Saved')
        expect(config('retention')).toMatchObject({
            defaultMonths: 24,
            programs: { P1: 12 },
        })
        // The form shows what central has.
        expect(card.querySelector('input')!.value).toBe('24')
    })

    // Written by hand, or under other limits: the value a manager means to correct.
    it.each([
        {
            key: 'tokens',
            title: 'Token lifetime',
            field: 0,
            stored: { expiryDays: 3 },
            corrected: { expiryDays: 30 },
        },
        {
            key: 'retention',
            title: 'Tracker retention',
            field: 1,
            stored: { defaultMonths: 6, programs: { P1: 5000 } },
            corrected: { defaultMonths: 6, programs: { P1: 30 } },
        },
    ])(
        'correct a stored value outside the limits: $key',
        async ({ key, title, field, stored, corrected }) => {
            mockCentral.api.store['facility-hub-config'] = { [key]: stored }
            mockCentral.api.protect('facility-hub-config', key)
            const card = (await open())(title)
            const input = card.querySelectorAll('input')[field]
            act(() => {
                Object.getOwnPropertyDescriptor(
                    HTMLInputElement.prototype,
                    'value'
                )!.set!.call(input, '30')
                input.dispatchEvent(new Event('input', { bubbles: true }))
            })
            await clickIn(card, 'Save')
            expect(card.textContent).toContain('Saved')
            expect(config(key)).toMatchObject(corrected)
        }
    )

    it('keep what was typed when a later read fails', async () => {
        const api = mockCentral.api
        const client = new QueryClient({
            defaultOptions: { queries: { retry: false } },
        })
        const card = (await open(client))('Tracker retention')
        const input = card.querySelector('input')!
        act(() => {
            Object.getOwnPropertyDescriptor(
                HTMLInputElement.prototype,
                'value'
            )!.set!.call(input, '30')
            input.dispatchEvent(new Event('input', { bubbles: true }))
        })
        api.cutNext.add('GET /dataStore/facility-hub-config/tokens')
        act(() => void client.refetchQueries(['adminEntry']))
        await settle()
        const page = card.parentElement!
        expect(page.textContent).toContain('Could not refresh')
        expect(page.textContent).toContain('Failed to fetch')
        expect(page.contains(input)).toBe(true)
        expect(input.value).toBe('30')
    })

    it('turn the count of overwrites off and on (review O-39)', async () => {
        const api = mockCentral.api
        const card = (await open())('Offline saves over newer changes')
        const box = card.querySelector<HTMLInputElement>(
            'input[type=checkbox]'
        )!
        expect(box.checked).toBe(true)
        act(() => box.click())
        await clickIn(card, 'Save')
        expect(config('overwrites')).toMatchObject({ off: true })
        expect(api.sharing['meta-facility-hub-config-overwrites']).toBeDefined()
        act(() => box.click())
        await clickIn(card, 'Save')
        expect(config('overwrites')).toMatchObject({ off: false })
    })
})
