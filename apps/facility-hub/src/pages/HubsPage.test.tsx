import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import React from 'react'
import { createRoot } from 'react-dom/client'
import { act } from 'react-dom/test-utils'
import { HubsPage } from './HubsPage'
import { FakeApi } from '@/hubaccount/fakeApi'

// React's act() outside a testing library.
;(
    globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }
).IS_REACT_ACT_ENVIRONMENT = true

const mockCentral = { api: new FakeApi() }
jest.mock('@/api/useApi', () => ({
    useApi: () => mockCentral.api,
    listNamespace: async (api: FakeApi, ns: string) =>
        api.store[ns]
            ? Object.entries(api.store[ns]).map(([key, value]) => ({
                  key,
                  value,
              }))
            : [],
}))
jest.mock('react-router-dom', () => ({
    Link: () => null,
    useNavigate: () => () => undefined,
}))

const settle = async () => {
    for (let i = 0; i < 20; i++) {
        await act(() => new Promise((r) => setTimeout(r, 3)))
    }
}

const open = async () => {
    const div = document.createElement('div')
    const client = new QueryClient({
        defaultOptions: { queries: { retry: false } },
    })
    act(() => {
        createRoot(div).render(
            <QueryClientProvider client={client}>
                <HubsPage />
            </QueryClientProvider>
        )
    })
    await settle()
    return { div, client }
}

// Hub owners write the registry (review O-39).
it('lists the hubs when an entry is malformed', async () => {
    const api = mockCentral.api
    api.superuser = true
    api.store['facility-hub-registry'] = {
        'hub-a': { facilityName: 'Good clinic', status: 'active' },
        'hub-b': { facilityName: 5, hubVersion: {} },
        'hub-c': 'text',
    }
    const { div } = await open()
    expect(div.textContent).toContain('Good clinic')
    expect(div.querySelectorAll('[data-hub]')).toHaveLength(3)
})

it('keeps the list and what was typed when a later read fails', async () => {
    const api = mockCentral.api
    api.superuser = true
    api.store['facility-hub-registry'] = {
        'hub-a': {
            facility: 'Facility001',
            facilityName: 'Good clinic',
            status: 'active',
        },
    }
    const request = api.request.bind(api)
    let cut = false
    api.request = async (method, path, body) => {
        if (path.startsWith('/organisationUnits')) {
            if (cut) {
                throw new TypeError('Failed to fetch')
            }
            return { organisationUnits: [] }
        }
        return request(method, path, body)
    }
    const { div, client } = await open()
    const search = div.querySelector('input')!
    act(() => {
        Object.getOwnPropertyDescriptor(
            HTMLInputElement.prototype,
            'value'
        )!.set!.call(search, 'good')
        search.dispatchEvent(new Event('input', { bubbles: true }))
    })
    cut = true
    act(() => void client.refetchQueries(['hubs']))
    await settle()
    expect(div.textContent).toContain('Could not refresh')
    expect(div.textContent).toContain('Failed to fetch')
    expect(div.textContent).toContain('Good clinic')
    expect(div.querySelector('input')).toBe(search)
    expect(search.value).toBe('good')
})
