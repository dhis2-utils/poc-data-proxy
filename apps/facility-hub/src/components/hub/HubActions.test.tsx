import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import React from 'react'
import { createRoot } from 'react-dom/client'
import { act } from 'react-dom/test-utils'
import { RevokeTokens, UndoReplacement } from './HubActions'
import { FakeApi } from '@/hubaccount/fakeApi'
import { retiredEntry } from '@/hubs/registry'
import { HubRow } from '@/hubs/useHubs'

// React's act() outside a testing library.
;(
    globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }
).IS_REACT_ACT_ENVIRONMENT = true

const mockCentral = { api: new FakeApi() }
jest.mock('@/api/useApi', () => ({ useApi: () => mockCentral.api }))

const settle = async () => {
    for (let i = 0; i < 15; i++) {
        await act(() => new Promise((r) => setTimeout(r, 3)))
    }
}

const show = async (page: () => React.ReactElement) => {
    const div = document.createElement('div')
    document.body.appendChild(div)
    const client = new QueryClient({
        defaultOptions: { queries: { retry: false } },
    })
    const root = createRoot(div)
    const draw = async () => {
        act(() => {
            root.render(
                <QueryClientProvider client={client}>
                    {page()}
                </QueryClientProvider>
            )
        })
        await settle()
    }
    await draw()
    return { div, draw }
}

const button = (label: string) =>
    [...document.body.querySelectorAll('button')]
        .filter((b) => b.textContent === label)
        .pop()

const click = async (label: string) => {
    act(() => button(label)!.click())
    await settle()
}

// The hub list as the page reads it again.
const rows = (): HubRow[] =>
    Object.keys(mockCentral.api.store['facility-hub-registry']).map((id) => {
        const registry = mockCentral.api.entry('facility-hub-registry', id)!
        return {
            id,
            registry,
            flags: [],
            waiting: false,
            retired: retiredEntry(registry),
        }
    })

// Each step cut short by a lost connection must show, and be offered again.
describe('hub actions cut short', () => {
    beforeEach(() => {
        mockCentral.api = new FakeApi()
        document.body.innerHTML = ''
    })

    it('offers to finish revoking, and nothing once it is done (review O-29)', async () => {
        const api = mockCentral.api
        api.apiTokens.add('t1').add('t2')
        api.store['facility-hub-registry'] = {
            'hub-a': { status: 'active', tokens: ['t1', 't2'] },
        }
        api.cutNext.add('DELETE /apiToken/t2')
        const page = () => <RevokeTokens hub={rows()[0]} />
        const { div, draw } = await show(page)
        await click('Revoke all tokens of this hub')
        await click('Revoke')
        await draw()
        expect(div.textContent).toContain('Not finished')
        expect(div.textContent).toContain('Failed to fetch')

        // Opened again later.
        document.body.innerHTML = ''
        const later = await show(page)
        expect(later.div.textContent).toContain('its tokens may still work')
        await click('Finish revoking')
        await click('Revoke')
        expect(later.div.textContent).toContain('Hub revoked')
        expect([...api.apiTokens]).toEqual([])

        document.body.innerHTML = ''
        expect((await show(page)).div.textContent).toBe('')
    })

    // Central answers the same for a token that is gone and one it will not let this
    // user delete, which keeps working (review O-29).
    it('warns when central did not delete a token the hub listed', async () => {
        const api = mockCentral.api
        api.store['facility-hub-registry'] = {
            'hub-a': { status: 'active', tokens: ['notshared'] },
        }
        const { div } = await show(() => <RevokeTokens hub={rows()[0]} />)
        await click('Revoke all tokens of this hub')
        await click('Revoke')
        expect(div.textContent).toContain(
            'Hub revoked, but a token may still work'
        )
        expect(div.querySelector('.valid')).toBeNull()
        expect(div.querySelector('.warning')).not.toBeNull()
    })

    it('does not say revoked when the hub was not told (review O-29)', async () => {
        const api = mockCentral.api
        api.addUser('HubUser0001', { username: 'hub-a' })
        api.store['facility-hub-registry'] = { 'hub-a': { status: 'active' } }
        api.failNext['GET /dataStore/facility-hub-keys/hub-a'] = 503
        const { div } = await show(() => <RevokeTokens hub={rows()[0]} />)
        await click('Revoke all tokens of this hub')
        await click('Revoke')
        expect(div.textContent).toContain('Not revoked')
        expect(div.textContent).not.toContain('Hub revoked')
        // No key at all on central: revoked, with a warning.
        await click('Revoke')
        expect(div.textContent).toContain('the hub was not told')
    })

    it('offers to finish an undo (review O-30)', async () => {
        const api = mockCentral.api
        api.store['facility-hub-registry'] = {
            'hub-old': { status: 'retired', retiredBy: 'hub-new' },
            'hub-new': { status: 'active' },
        }
        api.cutNext.add('PUT /dataStore/facility-hub-registry/hub-new')
        const page = () => <UndoReplacement hub={rows()[0]} hubs={rows()} />
        const { draw } = await show(page)
        await click('Undo this replacement')
        await click('Undo')
        await draw()
        document.body.innerHTML = ''
        await show(page)
        await click('Finish undoing')
        await click('Undo')
        expect(rows().map((h) => h.registry.status)).toEqual([
            'active',
            'retired',
        ])
        document.body.innerHTML = ''
        expect((await show(page)).div.textContent).toBe('')
    })
})
