import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import React from 'react'
import { createRoot } from 'react-dom/client'
import { act } from 'react-dom/test-utils'
import { ApprovalsPage } from './ApprovalsPage'
import { HubPage } from './HubPage'
import { accountCode, toBase64 } from '@/hubaccount/codes'
import { FakeApi } from '@/hubaccount/fakeApi'
import { writeAdminEntry } from '@/hubs/adminEntry'

// React's act() outside a testing library.
;(
    globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }
).IS_REACT_ACT_ENVIRONMENT = true

// The fake central, whose link goes down once an account is handed over.
class Central extends FakeApi {
    down = false

    async request(method: string, path: string, body?: unknown) {
        if (this.down) {
            throw new TypeError('Failed to fetch')
        }
        if (path.startsWith('/organisationUnits?')) {
            return { organisationUnits: [] }
        }
        const res = await super.request(method, path, body)
        this.down =
            method === 'PUT' &&
            path === '/dataStore/facility-hub-registry/hub-b'
        return res
    }
}

const mockCentral = { api: new Central() }
jest.mock('@/api/useApi', () => ({
    useApi: () => mockCentral.api,
    listNamespace: async (api: FakeApi, ns: string) =>
        api.store[ns]
            ? (
                  (await api.request('GET', `/dataStore/${ns}`)) as {
                      entries: unknown[]
                  }
              ).entries
            : [],
}))
jest.mock('react-router-dom', () => ({
    Link: () => null,
    useParams: () => ({ id: 'hub-b' }),
}))
jest.mock('@dhis2/app-runtime', () => ({
    useConfig: () => ({ baseUrl: '' }),
}))

const settle = async () => {
    for (let i = 0; i < 20; i++) {
        await act(() => new Promise((r) => setTimeout(r, 3)))
    }
}

const button = (label: string) =>
    [...document.body.querySelectorAll('button')]
        .filter((b) => b.textContent === label)
        .pop()

const click = async (label: string) => {
    act(() => button(label)!.click())
    await settle()
}

// The page reads the hubs again after the approval: failing, it must not take the
// result away, nor offer to approve again (review O-34).
it.each([
    ['the approvals page', ApprovalsPage],
    ["the hub's page", HubPage],
])(
    'keeps an approval on %s when the link stays down after it',
    async (_name, Page) => {
        document.body.innerHTML = ''
        const api = new Central()
        mockCentral.api = api
        api.superuser = true
        const pub = new Uint8Array(32).fill(9)
        const facility = 'DiszpKrYNg8'
        api.store['facility-hub-registry'] = {
            'hub-b': {
                facility,
                status: 'active',
                accountRequested: true,
                boxKey: toBase64(pub),
            },
        }
        await writeAdminEntry(api, {
            key: 'accounts',
            value: { group: 'G', role: 'R' },
        })
        const div = document.createElement('div')
        document.body.appendChild(div)
        const client = new QueryClient({
            defaultOptions: { queries: { retry: false } },
        })
        act(() => {
            createRoot(div).render(
                <QueryClientProvider client={client}>
                    <Page />
                </QueryClientProvider>
            )
        })
        await settle()
        await click('Approve')
        const input = document.querySelector<HTMLInputElement>('input')!
        act(() => {
            Object.getOwnPropertyDescriptor(
                HTMLInputElement.prototype,
                'value'
            )!.set!.call(input, accountCode(pub, 'hub-b', facility))
            input.dispatchEvent(new Event('input', { bubbles: true }))
        })
        await click('Approve')
        expect(api.down).toBe(true)
        // The rest of the page too, as when the user comes back to its tab.
        act(() => void client.invalidateQueries())
        await settle()
        const text = () => document.body.textContent
        expect(text()).toContain('Approved')
        expect(text()).toContain('Could not refresh')
        expect(button('Sign the settings again')).toBeDefined()

        api.down = false
        act(() => void client.invalidateQueries())
        await settle()
        await click('Sign the settings again')
        expect(text()).toContain('Approved')
        expect(text()).not.toContain('Could not refresh')
        expect(text()).not.toContain('The settings do not reach it yet')
        expect(
            api.entry('facility-hub-admin', 'accounts')?.codes
        ).toHaveProperty('hub-b')
    }
)
