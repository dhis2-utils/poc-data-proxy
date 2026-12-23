import { csvText } from './format'

describe('csvText', () => {
    it('starts with the byte order mark Excel needs to read accents', () => {
        expect(csvText([['Facility'], ['Santé']])).toBe(
            '\ufeff"Facility"\n"Santé"'
        )
    })

    it('quotes, and keeps a cell from being read as a formula', () => {
        expect(csvText([['a "b" c', '=1+1']])).toBe(
            '\ufeff"a ""b"" c","\'=1+1"'
        )
    })
})
