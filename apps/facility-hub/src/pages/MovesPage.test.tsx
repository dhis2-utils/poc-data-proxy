import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import React from 'react'
import { createRoot } from 'react-dom/client'
import { act } from 'react-dom/test-utils'
import { MovesPage } from './MovesPage'
import { FakeApi } from '@/hubaccount/fakeApi'

// React's act() outside a testing library.
;(
    globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }
).IS_REACT_ACT_ENVIRONMENT = true

const mockCentral = { api: new FakeApi() }
jest.mock('@/api/useApi', () => ({
    useApi: () => mockCentral.api,
    listNamespace: async () => [],
}))
jest.mock('@dhis2/app-runtime', () => ({
    useConfig: () => ({ baseUrl: 'https://central.example.org' }),
}))

const settle = async () => {
    for (let i = 0; i < 20; i++) {
        await act(() => new Promise((r) => setTimeout(r, 3)))
    }
}

const click = async (label: string) => {
    const all = [...document.body.querySelectorAll('button')].filter(
        (b) => b.textContent === label
    )
    // The dialog's button comes after the page's.
    act(() => all[all.length - 1].click())
    await settle()
}

const text = () => document.body.textContent

const announced = () =>
    mockCentral.api.entry('facility-hub-admin', 'central-move')

const setMove = (move: Record<string, unknown>) => {
    mockCentral.api.store['facility-hub-admin']['central-move'] = move
}

const open = async () => {
    const div = document.createElement('div')
    document.body.appendChild(div)
    act(() => {
        createRoot(div).render(
            <QueryClientProvider client={new QueryClient()}>
                <MovesPage />
            </QueryClientProvider>
        )
    })
    await settle()
}

const announce = async (url: string) => {
    const input = document.body.querySelector<HTMLInputElement>(
        'input[name=planned]'
    )!
    act(() => {
        Object.getOwnPropertyDescriptor(
            HTMLInputElement.prototype,
            'value'
        )!.set!.call(input, url)
        input.dispatchEvent(new Event('input', { bubbles: true }))
    })
    await click('Announce')
    await click('Announce')
}

// Two managers must not undo each other's announcement (review O-32).
describe('the planned move', () => {
    const CHANGED = 'The planned move was changed meanwhile'
    const first = { url: 'https://first.example.org' }
    const second = { url: 'https://second.example.org' }
    beforeEach(() => {
        document.body.innerHTML = ''
        const api = (mockCentral.api = new FakeApi())
        api.superuser = true
        api.store['facility-hub-admin'] = {
            accounts: { group: 'G', role: 'R' },
            'central-move': first,
        }
        api.protect('facility-hub-admin', 'accounts')
        api.protect('facility-hub-admin', 'central-move')
    })

    it('is withdrawn by writing it empty', async () => {
        await open()
        await click('Withdraw')
        expect(announced()?.url).toBeUndefined()
        expect(text()).toContain('No move announced.')
        expect(text()).not.toContain('Not saved')
    })

    it.each([
        ['another address', second],
        ['another time', { ...first, from: '2027-01-01T08:00:00.000Z' }],
    ])(
        'is not withdrawn once another manager announced %s',
        async (_name, newer) => {
            await open()
            setMove(newer)
            await click('Withdraw')
            expect(announced()).toEqual(newer)
            expect(text()).toContain(CHANGED)
            // The page shows the newer one, which can then be withdrawn.
            expect(text()).toContain(`Announced – ${newer.url}`)
            await click('Withdraw')
            expect(announced()?.url).toBeUndefined()
        }
    )

    it("does not replace another manager's announcement unseen", async () => {
        setMove({})
        await open()
        setMove(second)
        await announce(first.url)
        expect(announced()).toEqual(second)
        expect(text()).toContain(CHANGED)
        await announce(first.url)
        expect(announced()?.url).toBe(first.url)
    })

    // Hubs ignore such an entry, and a manager must be able to put it right.
    it('replaces what someone who is no manager wrote', async () => {
        const api = mockCentral.api
        api.addUser('SomeoneElse')
        api.creators['facility-hub-admin/central-move'] = 'SomeoneElse'
        await open()
        await announce(second.url)
        expect(announced()?.url).toBe(second.url)
        expect(text()).not.toContain('Not saved')
    })
})
