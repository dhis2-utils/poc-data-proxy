import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import React from 'react'
import { createRoot } from 'react-dom/client'
import { act } from 'react-dom/test-utils'
import { ApproveDialog } from './ApproveDialog'
import { accountCode, toBase64 } from '@/hubaccount/codes'
import { FakeApi } from '@/hubaccount/fakeApi'
import { writeAdminEntry } from '@/hubs/adminEntry'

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

describe('ApproveDialog', () => {
    // The approval stands: told "Not approved", a manager would approve again, which
    // central refuses (review O-34).
    it('shows an approval as done when signing the settings fails, and signs again', async () => {
        const api = new FakeApi()
        mockCentral.api = api
        const pub = new Uint8Array(32).fill(9)
        const facility = 'DiszpKrYNg8'
        const registry = {
            facility,
            status: 'active',
            accountRequested: true,
            boxKey: toBase64(pub),
        }
        api.store['facility-hub-registry'] = { 'hub-b': registry }
        await writeAdminEntry(api, { key: 'release', value: { version: '1' } })
        api.cutNext.add('GET /dataStore/facility-hub-admin/release')
        await show(() => (
            <ApproveDialog
                hub={{
                    id: 'hub-b',
                    registry,
                    flags: [],
                    waiting: true,
                    retired: false,
                }}
                settings={{ group: 'G', role: 'R' }}
                onClose={() => undefined}
            />
        ))
        const input = document.querySelector<HTMLInputElement>('input')!
        act(() => {
            Object.getOwnPropertyDescriptor(
                HTMLInputElement.prototype,
                'value'
            )!.set!.call(input, accountCode(pub, 'hub-b', facility))
            input.dispatchEvent(new Event('input', { bubbles: true }))
        })
        await click('Approve')
        const text = () => document.body.textContent
        expect(
            api.entry('facility-hub-registry', 'hub-b')?.account
        ).toBeTruthy()
        expect(text()).not.toContain('Not approved')
        expect(text()).toContain('Approved')
        expect(text()).toContain('The settings do not reach it yet')
        expect(button('Approve')).toBeUndefined()

        await click('Sign the settings again')
        expect(text()).not.toContain('The settings do not reach it yet')
        expect(
            api.entry('facility-hub-admin', 'release')?.codes
        ).toHaveProperty('hub-b')
    })
})
