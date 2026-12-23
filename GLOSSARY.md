# Facility hub

The facility hub keeps DHIS2 tracker and aggregate data at a facility, serves its clients while the connection to central is down, and sends their changes to central when it is back.

## Refusals

**Refused change**:
A change made through the hub that central refused when the hub sent it.
_Avoid_: rejection, rejected change, failed sync

**Blocked change**:
A change the hub did not send because a change it depends on is a **Refused change**: an enrollment or event under a refused person or enrollment, or a relationship with a refused person at either end. A Resend or Discard of the change that blocks it takes it along.
_Avoid_: child refusal, E5000 change

**Issue**:
The hub's record of one **Refused change** or **Blocked change**, reported to central so that hub managers can see it.
_Avoid_: error, conflict

**Superseded refusal**:
A **Refused change** that stays open although central took something newer for the record: central's version changed, or a later save of other fields was accepted. It closes when central accepts a later save that sets every field it held, or when a hub manager uses Resend or Discard.
_Avoid_: resolved, overwritten

**Unanswered save**:
A save central gives no answer, or only an error, while it answers other requests. After a day of that the hub refuses it. During an outage a save is waiting, not unanswered.
_Avoid_: failed save, timeout
