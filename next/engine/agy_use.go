package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/agylogin"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

type agyOps struct{ mu sync.Mutex }

// AgyExclusive serializes account publication, removal, provider switches and held-runtime recovery.
func (s *Service) AgyExclusive() (end func(), ok bool) {
	if !s.agyOps.mu.TryLock() {
		return nil, false
	}
	return s.agyOps.mu.Unlock, true
}

// agyAccountOf finds an added account by its id or its label.
func (s *AccountActions) agyAccountOf(ctx context.Context, name string) (store.AgyAccount, error) {
	accounts, err := s.service.store.AgyAccounts(ctx)
	if err != nil {
		return store.AgyAccount{}, err
	}
	var found []store.AgyAccount
	for _, account := range accounts {
		if string(account.ID) == name {
			return account, nil
		}
		if account.Label == name {
			found = append(found, account)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return store.AgyAccount{}, fmt.Errorf("no Antigravity account %q; the list is `dyna accounts`", name)
	}
	return store.AgyAccount{}, fmt.Errorf("%d Antigravity accounts are labelled %q; name one by its id", len(found), name)
}

// Keep explicit refusals for older clients. No host, token or account lookup.
func (s *AccountActions) AgyUse(_ context.Context, caller contract.Principal, _ contract.AgyUseRequest) (contract.AgyUseResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalOwner {
		return contract.AgyUseResponse{}, forbidden()
	}
	return contract.AgyUseResponse{}, &contract.Error{Code: contract.ErrConflict, Message: contract.AgyLegacyRetired}
}

func (s *Service) HostAgySeed(_ context.Context, caller contract.Principal, _ contract.HostAgySeedRequest) (contract.HostAgySeedResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalOwner {
		return contract.HostAgySeedResponse{}, forbidden()
	}
	return contract.HostAgySeedResponse{}, &contract.Error{Code: contract.ErrConflict, Message: contract.AgyLegacyRetired}
}

// AgyImport is `dyna agy import LABEL --file NAME`: it takes a sign-in the owner made outside Dyna as an account the owner labels. NAME is a
// plain name in the engine host's agy accounts folder, which boxes do not mount: a token file, or a sign-in folder (such as accounts/second)
// whose antigravity-acp/antigravity-oauth-token is taken. No component of the path is a link. The token is copied whole, never parsed or
// logged, and the label is the owner's. Dyna never reads main, the folder boxes write. The account is stored but not activated.
func (s *AccountActions) AgyImport(ctx context.Context, caller contract.Principal, req contract.AgyImportRequest) (contract.AgyImportResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalOwner {
		return contract.AgyImportResponse{}, forbidden()
	}
	if req.Active {
		return contract.AgyImportResponse{}, &contract.Error{Code: contract.ErrConflict, Message: contract.AgyLegacyRetired}
	}
	label, ok := model.CleanAccountLabel(req.Label)
	if !ok {
		return contract.AgyImportResponse{}, invalid("invalid account label")
	}
	if req.File == "" || req.File != filepath.Base(req.File) || req.File == "." || req.File == ".." || strings.ContainsAny(req.File, "/\\\x00") {
		return contract.AgyImportResponse{}, invalid("name the token file with --file: a plain file name in the agy accounts folder, not a path")
	}
	if req.File == filepath.Base(s.service.layout.HostAgyAccount()) {
		return contract.AgyImportResponse{}, invalid("main is the folder boxes write; import the sign-in folder or a copy of the token")
	}
	end, ok := s.service.AgyExclusive()
	if !ok {
		return contract.AgyImportResponse{}, &contract.Error{Code: contract.ErrConflict, Message: errAgyBusy.Error()}
	}
	defer end()
	use, err := s.service.store.AgyUse(ctx)
	if err != nil {
		return contract.AgyImportResponse{}, failure(err)
	}
	if use.Held {
		return contract.AgyImportResponse{}, &contract.Error{Code: contract.ErrConflict, Message: "an old Antigravity switch is unfinished; preserve the sign-ins and ask the owner to review it"}
	}
	layout := s.service.layout
	source, err := agyImportSource(layout.HostAgyAccounts(), req.File)
	if err != nil {
		return contract.AgyImportResponse{}, invalid(err.Error())
	}
	tmp, err := agylogin.CopyToken(source, layout.HostAgyTokens())
	if err != nil {
		return contract.AgyImportResponse{}, invalid(err.Error())
	}
	defer os.Remove(tmp)
	id, err := store.NewAgyAccountID()
	if err != nil {
		return contract.AgyImportResponse{}, failure(err)
	}
	dest := layout.HostAgyToken(string(id))
	err = s.PublishAgy(ctx, id, label, func() error {
		return os.Rename(tmp, dest)
	})
	if err != nil {
		return contract.AgyImportResponse{}, failure(err)
	}
	return contract.AgyImportResponse{Account: id}, nil
}

// agyImportSource is the token file an import of name reads: the file itself, or inside a folder of that name the account's token file.
// The name, and the two folders inside it, must not be links; the file itself is opened without following one by CopyToken.
func agyImportSource(accounts, name string) (string, error) {
	path := filepath.Join(accounts, name)
	info, err := os.Lstat(path)
	if err != nil {
		return "", errors.New("there is no token file to copy")
	}
	if info.Mode().IsRegular() {
		return path, nil
	}
	if !info.IsDir() {
		return "", errors.New("there is no token file to copy")
	}
	path = filepath.Join(path, "antigravity-acp")
	if info, err := os.Lstat(path); err != nil || !info.IsDir() {
		return "", errors.New("there is no token file to copy")
	}
	return filepath.Join(path, "antigravity-oauth-token"), nil
}
